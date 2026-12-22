package imagesign

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/filecopy"
	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
)

// SignDirectory copies the image directory in to the new directory out. In the copy it signs the
// UKI and the boot loader of the raw image and of each ISO with the Secure Boot db key. It then
// checks them like firmware that has cert in db. It returns the names of the signed disk images.
//
// The copy resolves symlinks and keeps disk images sparse. If out already exists, SignDirectory
// fails before it copies anything. out is created with atomicfile.NewDir, so it only appears once
// every image is signed.
func SignDirectory(ctx context.Context, in, out, key, cert string) ([]string, error) {
	info, err := os.Stat(in)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is no image directory", in)
	}
	if err := checkSecureBoot(in); err != nil {
		return nil, err
	}
	if err := atomicfile.CheckNew(out); err != nil {
		return nil, err
	}
	disks, err := diskImages(in)
	if err != nil {
		return nil, err
	}
	signer, err := secureboot.LoadSigner(key, cert)
	if err != nil {
		return nil, err
	}
	certs, err := readCerts(cert)
	if err != nil {
		return nil, err
	}
	var names []string
	err = atomicfile.NewDir(out, func(tmp string) error {
		if err := copyTree(ctx, in, tmp); err != nil {
			return err
		}
		for _, d := range disks {
			raw := filepath.Join(tmp, d.name)
			parts, err := image.ReadPartitions(filepath.Join(tmp, d.partitions))
			if err != nil {
				return err
			}
			esp, err := image.FindPartition(parts, "esp")
			if err != nil {
				return fmt.Errorf("%s: %w", d.partitions, err)
			}
			if err := signImage(raw, esp.Offset, signer); err != nil {
				return err
			}
			if err := verify(raw, esp.Offset, certs); err != nil {
				return fmt.Errorf("%s: %w", d.name, err)
			}
			names = append(names, d.name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// checkSecureBoot returns an error if the metadata.json of an image directory has a platform whose
// format does not support Secure Boot. The metadata.json of the installer has no platform, and a
// directory without metadata.json only has raw images. Both can be signed.
func checkSecureBoot(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	md, err := schema.ParseMetadata(data)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if md.Platform == "" {
		return nil
	}
	f, err := ociimage.FormatOfPlatform(md.Platform)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	return checkFormat(dir, f)
}

// checkFormat returns an error for an image in dir if images of the format f do not boot with
// Secure Boot.
func checkFormat(dir string, f ociimage.Format) error {
	if !f.SecureBoot() {
		return fmt.Errorf("%s holds an image of the %s format: %w", dir, f.Name(), ErrNoSecureBoot)
	}
	return nil
}

// ErrNoSecureBoot is the error for an image whose format does not support Secure Boot. A container
// image, for example, has no UKI or boot loader to sign.
var ErrNoSecureBoot = errors.New("an image of that format has no UKI or boot loader that Secure Boot checks")

// diskImage is a disk image in an image directory, with the file that describes its partitions.
type diskImage struct{ name, partitions string }

// diskImages finds the disk images in an image directory. These are the only raw image, which
// repart-output.json describes, and each ISO, which the .json file with the same name describes. It
// checks that these files exist before SignDirectory copies anything.
func diskImages(dir string) ([]diskImage, error) {
	raw, err := image.FindRaw(dir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	disks := []diskImage{{filepath.Base(raw), "repart-output.json"}}
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".iso" {
			disks = append(disks, diskImage{e.Name(), e.Name() + ".json"})
		}
	}
	for _, d := range disks {
		if _, err := os.Stat(filepath.Join(dir, d.partitions)); err != nil {
			return nil, err
		}
	}
	return disks, nil
}

// errNotFileOrDir is the error of copyTree for an entry that is neither a regular file nor a
// directory after its symlink is resolved, such as a FIFO or a socket.
var errNotFileOrDir = errors.New("not a regular file or a directory")

// copyTree copies the entries of the directory src into dst and resolves symlinks. Disk images are
// copied as sparse files. A dangling symlink is refused, and so is any entry that is neither a
// regular file nor a directory. A FIFO, for example, would block the copy.
func copyTree(ctx context.Context, src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		info, err := os.Stat(from)
		if err != nil {
			return fmt.Errorf("%s: %w", from, err)
		}
		switch {
		case info.IsDir():
			if err := os.Mkdir(to, 0o755); err != nil {
				return err
			}
			if err := copyTree(ctx, from, to); err != nil {
				return err
			}
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s: %w", from, errNotFileOrDir)
		case filepath.Ext(e.Name()) == ".raw" || filepath.Ext(e.Name()) == ".iso":
			if err := filecopy.Sparse(ctx, from, to); err != nil {
				return err
			}
		default:
			if err := filecopy.File(from, to, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// verify checks the UKI and the boot loader on the image's ESP like firmware that has the
// certificates in db.
func verify(raw string, espOffset int64, certs []*x509.Certificate) error {
	dir, err := os.MkdirTemp("", "imagesign-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	b, err := image.ExtractBinaries(raw, espOffset, dir, true)
	if err != nil {
		return err
	}
	for _, f := range []struct{ what, path string }{{"UKI", b.UKI}, {"boot loader", b.BootLoader}} {
		if err := verifyFile(f.path, certs); err != nil {
			return fmt.Errorf("Secure Boot would refuse the %s: %w", f.what, err)
		}
	}
	return nil
}

// verifyFile checks an EFI binary like firmware that has the certificates in db and decides whether
// to run it.
func verifyFile(path string, certs []*x509.Certificate) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return secureboot.VerifyAgainst(f, info.Size(), certs)
}

// readCerts reads the PEM certificates of a db signer.
func readCerts(cert string) ([]*x509.Certificate, error) {
	certPEM, err := os.ReadFile(cert)
	if err != nil {
		return nil, err
	}
	certs, err := pki.ParseBundle(string(certPEM))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cert, err)
	}
	return certs, nil
}
