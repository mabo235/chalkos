package upgrade

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// Header describes an image that an install or upgrade receives. The parts follow the header in
// this order: the store, its hash tree, the UKI and, in an install, the boot loader.
type Header struct {
	ImageID string
	// Platform is the platform the image is built for, such as metal or kvm.
	Platform string
	// Architecture is the architecture the image runs on, in systemd's spelling: x86-64 or arm64.
	Architecture string
	// Image describes the store that is written to a slot: its root hash, the store and its hash
	// tree.
	storeslot.Image
	UKI imagepart.Part
	// BootLoader is zero if the image has none.
	BootLoader imagepart.Part
	// Provenance says which source the image was built from. The node records and shows it.
	Provenance Provenance
}

// maxUKI limits the size of an image's UKI, which must fit on the ESP next to another one.
const maxUKI = 512 << 20

// maxBootLoader limits the size of an image's boot loader. systemd-boot takes about 100 KiB.
const maxBootLoader = 16 << 20

// Validate checks that the header describes an image whose parts can be received.
func (h Header) Validate() error {
	_, known := arch.ByName(h.Architecture)
	switch {
	case h.ImageID == "" || h.Platform == "":
		return errors.New("the image's ID and platform are required")
	case !known:
		return fmt.Errorf("the image's architecture %q is none chalkos builds images for", h.Architecture)
	case len(h.RootHash) != sha256.Size:
		return errors.New("the root hash is not a SHA-256")
	case len(h.Store.SHA256) != sha256.Size || len(h.Verity.SHA256) != sha256.Size || len(h.UKI.SHA256) != sha256.Size:
		return errors.New("the SHA-256 sums of the store, the hash tree and the UKI are required")
	case h.Store.Size <= 0 || h.Verity.Size <= 0 || h.UKI.Size <= 0 || h.UKI.Size > maxUKI:
		return errors.New("the sizes of the store, the hash tree and the UKI are required")
	case h.BootLoader.Size < 0 || h.BootLoader.Size > maxBootLoader:
		return fmt.Errorf("the boot loader of %d bytes is larger than %d", h.BootLoader.Size, maxBootLoader)
	case h.BootLoader.Size > 0 && len(h.BootLoader.SHA256) != sha256.Size, h.BootLoader.Size == 0 && h.BootLoader.SHA256 != nil:
		return errors.New("the boot loader's size and SHA-256 are required together")
	}
	return nil
}

// ReceiveUKI writes the UKI, which comes next in the stream, to path and checks it with CheckUKI.
// systemd-boot must not find a file at path. ReceiveUKI returns the number of boot tries the image
// asks for.
func ReceiveUKI(path string, h Header, stream io.Reader, efivars string) (int, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("write the UKI to the ESP: %w", err)
	}
	defer f.Close()
	if err := h.UKI.Receive(f, stream, "UKI"); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, fmt.Errorf("write the UKI to the ESP: %w", err)
	}
	tries, err := CheckUKI(f, h, efivars)
	if err != nil {
		return 0, err
	}
	return tries, f.Close()
}

// CheckUKI checks the image's UKI against its header and returns its boot tries. The UKI must have
// the image's ID and platform and an empty IMAGE_VERSION, boot the image's store, be built for its
// architecture, and ask for a positive number of boot tries. If Secure Boot is enforced, the
// firmware must also accept its signature.
//
// A UKI that fails the check gives a RefusalError. This includes a file that is cut short or is not
// a UKI. A failure to read the UKI or the firmware's variables gives another error.
func CheckUKI(r io.ReaderAt, h Header, efivars string) (int, error) {
	db, dbx, enforced, err := secureboot.Databases(efivars)
	if err != nil {
		return 0, err
	}
	read := &readErrors{ReaderAt: r}
	tries, err := checkUKI(read, h)
	if err == nil && enforced {
		err = verifySignature(read, h.UKI.Size, db, dbx, "UKI")
	}
	switch {
	case err == nil:
		return tries, nil
	case read.err != nil:
		// Reading the UKI failed, which says nothing about the UKI itself. This is not a refusal.
		return 0, fmt.Errorf("read the UKI: %w", read.err)
	}
	return 0, refused(err)
}

// checkUKI does the checks of CheckUKI except for the signature.
func checkUKI(r io.ReaderAt, h Header) (int, error) {
	img, err := uki.Read(r)
	if err != nil {
		return 0, err
	}
	for _, field := range []struct{ name, uki, header string }{
		{"image ID", img.ID(), h.ImageID},
		{"platform", img.Platform(), h.Platform},
	} {
		if field.uki != field.header {
			return 0, fmt.Errorf("the UKI's %s is %q, but the image names %q", field.name, field.uki, field.header)
		}
	}
	if err := img.CheckImageVersion(); err != nil {
		return 0, err
	}
	if hash, err := img.UsrHash(); err != nil || !bytes.Equal(hash, h.RootHash) {
		return 0, errors.New("the UKI boots another store than the image carries")
	}
	if err := CheckArchitecture(r, h, "UKI"); err != nil {
		return 0, err
	}
	tries, err := strconv.Atoi(img.BootTries())
	if err != nil || tries < 1 {
		return 0, fmt.Errorf("the UKI's boot tries %q are not a positive number", img.BootTries())
	}
	return tries, nil
}

// readErrors reads through ReaderAt and keeps the first read error. It ignores io.EOF, which only
// means that a read reached the end, for example of a binary that is cut short.
type readErrors struct {
	io.ReaderAt
	err error
}

func (r *readErrors) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// CheckSecureBoot checks the signature of an EFI binary of the image, the UKI or the boot loader,
// against the firmware's db and dbx. The firmware does the same when it starts the binary. If
// Secure Boot is not enforced, it checks nothing.
func CheckSecureBoot(r io.ReaderAt, size int64, efivars, what string) error {
	db, dbx, enforced, err := secureboot.Databases(efivars)
	if err != nil || !enforced {
		return err
	}
	return verifySignature(r, size, db, dbx, what)
}

// verifySignature checks the signature of the EFI binary against db and dbx. what describes the
// binary in errors.
func verifySignature(r io.ReaderAt, size int64, db, dbx secureboot.Database, what string) error {
	if err := secureboot.VerifySignature(r, size, db, dbx); err != nil {
		return fmt.Errorf("Secure Boot would refuse the %s: %w", what, err)
	}
	return nil
}

// CheckArchitecture checks that an EFI binary of the image, the UKI or the boot loader, is built
// for the architecture in the header.
func CheckArchitecture(r io.ReaderAt, h Header, what string) error {
	arch, err := uki.Architecture(r)
	if err != nil {
		return fmt.Errorf("the %s: %w", what, err)
	}
	if arch != h.Architecture {
		return fmt.Errorf("the %s is built for %s, but the image names %s", what, arch, h.Architecture)
	}
	return nil
}
