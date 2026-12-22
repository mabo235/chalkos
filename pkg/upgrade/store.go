package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// Store is an image's store that an upgrade reads before the image boots. It is the slot's store,
// mounted read-only through dm-verity, so everything read from it is covered by the root hash.
type Store struct {
	// root is where the store is mounted. The image's store paths are in its nix/store.
	root string
	// Toplevel is the image's NixOS system from the init= of its UKI, such as
	// /nix/store/...-nixos-system-.... Its etc directory is the image's /etc.
	Toplevel string
}

// StoreMapping is the device-mapper name of the store that chalkd checks. This is an upgrade's
// store, or the one that an install from the installer wrote to the target disk. chalkd checks one
// store at a time.
const StoreMapping = "chalkos-upgrade-store"

// ReadFile reads the file at name, an absolute path in the image such as Toplevel+"/etc/...".
func (s Store) ReadFile(name string) ([]byte, error) {
	p, err := command.Resolve(s.root, name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// Resolve returns the path on this node of the file at name, an absolute path in the image. It
// follows links within the image. If the file does not exist, the error wraps fs.ErrNotExist.
func (s Store) Resolve(name string) (string, error) {
	return command.Resolve(s.root, name)
}

// Dir returns the path of the image's /nix/store on this node. A sandbox binds it over its own
// /nix/store to run the image's programs.
func (s Store) Dir() string { return filepath.Join(s.root, "nix", "store") }

// toplevel returns the NixOS system that a UKI's command line boots, which is the directory of its
// init=. Like the kernel, it uses the last init= before "--". The arguments after "--" are for init
// itself.
func toplevel(cmdline string) (string, error) {
	init := ""
	for _, arg := range strings.Fields(cmdline) {
		if arg == "--" {
			break
		}
		if v, ok := strings.CutPrefix(arg, "init="); ok {
			init = v
		}
	}
	if init == "" {
		return "", errors.New("the UKI's command line names no init=")
	}
	if !path.IsAbs(init) || path.Base(init) == "/" {
		return "", fmt.Errorf("the UKI's init=%s is no absolute path", init)
	}
	return path.Dir(path.Clean(init)), nil
}

// checkStore mounts the slot's store read-only through dm-verity with the image's root hash, passes
// it to n.CheckStore with the system that the UKI at ukiPath boots, and unmounts it. ran is true if
// the store was mounted and n.CheckStore ran. In that case err is the error of n.CheckStore.
func (n *Node) checkStore(ctx context.Context, h Header, slot storeslot.Slot, ukiPath string) (ran bool, err error) {
	err = n.mountStore(ctx, h.RootHash, slot, ukiPath, func(st Store) error {
		ran = true
		return n.CheckStore(ctx, st)
	})
	return ran, err
}

// ReadImage mounts the inactive slot's store through dm-verity, passes it to read, and unmounts it.
// The store must have the root hash rootHash. The system passed with it comes from the image's UKI
// on the ESP, which may be staged or a boot entry. ReadImage fails for the running image and for an
// image that is not in the slot. The caller must hold TableLock, if it is set.
func (n *Node) ReadImage(ctx context.Context, rootHash []byte, read func(Store) error) error {
	running, err := uki.RunningHash(n.Cmdline)
	if err != nil {
		return err
	}
	if bytes.Equal(rootHash, running) {
		return fmt.Errorf("%x is the running image, not one in the inactive slot", rootHash)
	}
	inactive, err := n.inactiveSlot(ctx, running)
	if err != nil {
		return err
	}
	if !inactive.Holds(rootHash) {
		return fmt.Errorf("the inactive slot does not hold the image %x", rootHash)
	}
	entries, err := esp.Entries(n.ESP)
	if err != nil {
		return err
	}
	if staged, ok, err := esp.Staged(n.ESP, n.OSRelease["IMAGE_ID"]); err != nil {
		return err
	} else if ok {
		entries = append(entries, staged)
	}
	i := slices.IndexFunc(entries, func(e esp.Entry) bool { return bytes.Equal(e.RootHash, rootHash) })
	if i < 0 {
		return fmt.Errorf("no UKI on the ESP boots the image %x", rootHash)
	}
	ctx = context.WithoutCancel(ctx)
	if err := n.releaseStore(ctx); err != nil {
		return err
	}
	return n.mountStore(ctx, rootHash, inactive, filepath.Join(n.ESP, esp.LinuxDir, entries[i].File), read)
}

// mountStore mounts the slot's store read-only through dm-verity with the root hash, passes it to
// read with the system that the UKI at ukiPath boots, and unmounts it.
func (n *Node) mountStore(ctx context.Context, rootHash []byte, slot storeslot.Slot, ukiPath string, read func(Store) error) error {
	system, err := UKISystem(ukiPath)
	if err != nil {
		return err
	}
	return OpenStore(ctx, n.Ops, n.StoreMount, rootHash, slot, system, read)
}

// UKISystem returns the NixOS system that the UKI at path boots, which is the directory of the
// init= in its command line.
func UKISystem(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	img, err := uki.Read(f)
	f.Close()
	if err != nil {
		return "", err
	}
	return toplevel(img.Cmdline)
}

// OpenStore mounts the slot's store read-only at dir, through dm-verity with the root hash, and
// creates dir if needed. It passes the store to read with system, the image's NixOS system in it.
// It then unmounts the store and closes its dm-verity device.
//
// The root hash covers everything that read finds: reading a block that does not match the hash
// tree fails. Programs in the store can be executed, because the image's checker runs from it.
// Set-user-ID bits have no effect and device files cannot be opened.
func OpenStore(ctx context.Context, ops hostops.Ops, dir string, rootHash []byte, slot storeslot.Slot, system string, read func(Store) error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := ops.OpenVerity(ctx, StoreMapping, slot.Data.Node, slot.Verity.Node, rootHash); err != nil {
		return fmt.Errorf("open the written store through dm-verity: %w", err)
	}
	mounted := false
	defer func() { closeStore(ctx, ops, dir, mounted) }()
	if err := ops.Mount(ctx, hostops.Mapper(StoreMapping), dir, "erofs", "ro,nosuid,nodev"); err != nil {
		return fmt.Errorf("mount the written store: %w", err)
	}
	mounted = true
	return read(Store{root: dir, Toplevel: system})
}

// releaseStore unmounts and closes a store that was left mounted or open by a check that did not
// finish, for example because chalkd was stopped. It does nothing if there is none.
func (n *Node) releaseStore(ctx context.Context) error {
	return hostops.Release(ctx, n.Ops, "the checked store", n.StoreMount, StoreMapping, n.Ops.CloseVerity)
}

// closeStore unmounts the checked store, if it is mounted, and closes its dm-verity device. It logs
// any errors.
func closeStore(ctx context.Context, ops hostops.Ops, dir string, mounted bool) {
	if mounted {
		if err := ops.Unmount(ctx, dir); err != nil {
			log.Printf("unmount the checked store: %v", err)
		}
	}
	if err := ops.CloseVerity(ctx, StoreMapping); err != nil {
		log.Printf("close the checked store: %v", err)
	}
}
