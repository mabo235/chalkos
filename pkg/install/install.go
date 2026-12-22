// Package install turns a node in maintenance mode into an installed node. If the node's image
// already runs from the boot disk, this happens in place. Otherwise the installer lays out a target
// disk first and writes the parts of the node's image to it. Every step can be repeated, so an
// interrupted install can run again. The node counts as installed once STATE has the installed
// marker, which is written last.
package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/node"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Installer has the tools and paths for an install.
type Installer struct {
	Run  tool.Runner
	Host storage.Host
	// Ops mounts the target's file systems and opens its volumes.
	Ops hostops.Ops
	// StateDir is the directory where the target's STATE is mounted during the install.
	StateDir string
	// BootDisk is udev's link to the disk from which the running image booted.
	BootDisk string
	// BootESP is the installer's own EFI system partition. It is mounted on demand.
	BootESP string
	// Definitions is the directory with the running image's repart definitions of the system
	// region.
	Definitions string
	// WorkDir is a directory for definitions and status during the install.
	WorkDir string
	// OpenDisk opens a disk for wiping. It waits for the disk's lock for a limited time or until
	// ctx ends.
	OpenDisk func(ctx context.Context, path string) (Disk, error)
	// Architecture is the machine's architecture, x86-64 or arm64 as in images.
	Architecture string
	// EFIVars is the path of efivarfs. If Secure Boot is on, the image's UKI and boot loader are
	// checked against the db and dbx there.
	EFIVars string
	// OpenPartition opens a partition of the target disk, for its store slots.
	OpenPartition func(p gpt.Partition, write bool) (storeslot.PartitionFile, error)
	// Change, when set, is called before each change to the target disk, its ESP, STATE and the
	// firmware's boot entries. If it returns an error, the install stops there.
	Change func(what string) error
	Now    func() time.Time
}

func (i *Installer) change(what string) error {
	if i.Change == nil {
		return nil
	}
	return i.Change(what)
}

// ForNode returns an Installer for an install in place on the running node. It uses the STATE that
// the node booted with, mounted at stateDir, and works in chalkd's runtime directory runDir.
func ForNode(stateDir, runDir string) *Installer {
	run := tool.ExecRunner{}
	return &Installer{
		Run:           run,
		Ops:           hostops.System(run),
		Host:          storage.DefaultHost(),
		StateDir:      stateDir,
		BootDisk:      "/dev/disk/chalk-boot-disk",
		Definitions:   "/etc/chalkos/repart.d",
		WorkDir:       filepath.Join(runDir, "install"),
		OpenDisk:      openExclusive,
		Architecture:  arch.Native().Name,
		EFIVars:       "/sys/firmware/efi/efivars",
		OpenPartition: storeslot.OpenPartition,
		Now:           time.Now,
	}
}

// ForInstaller returns an Installer for an install from the installer onto a target disk. It works
// in chalkd's runtime directory runDir and also mounts the target's STATE there.
func ForInstaller(runDir string) *Installer {
	i := ForNode(filepath.Join(runDir, "target"), runDir)
	i.BootESP = "/efi"
	return i
}

// InPlace installs the node on the disk it booted from. rootHash is that of the image that the
// installed node will boot, and the install writes this image's config slot. It is the running
// image, or one that req.Place writes to the inactive slot and req.ActivateImage makes boot next.
// The disk layout stays that of the image the node booted from.
func (i *Installer) InPlace(ctx context.Context, req Request, rootHash []byte) error {
	boot, err := i.checkInPlace(req, rootHash)
	if err != nil {
		return err
	}
	if req.Place != nil {
		checked, err := req.Place(ctx)
		if err != nil {
			return err
		}
		var id identity.Identity
		if err := json.Unmarshal(checked.Config.Identity, &id); err != nil {
			return fmt.Errorf("parse the identity the image's checker gave: %w", err)
		}
		req.Section, req.Config, req.State = id.Storage, checked.Config, checked.State
		// The checker of the placed image may translate the storage differently than chalkd.
		if boot, err = i.checkInPlace(req, rootHash); err != nil {
			return err
		}
	}
	defs, err := readDefinitions(i.Definitions)
	if err != nil {
		return err
	}
	// The following steps change STATE, VAR, the volumes and the ESP. A client that disconnects
	// must not kill a tool while it writes. If the client disconnected earlier, for example while
	// the image was pulled and placed, the install stops here. The inactive slot may then have the
	// placed image.
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if err := i.closeState(ctx); err != nil {
		return err
	}
	if err := i.installOn(ctx, boot, defs, req, rootHash); err != nil {
		return err
	}
	if err := i.randomizeESP(ctx, boot); err != nil {
		return err
	}
	if req.ActivateImage != nil {
		if err := req.ActivateImage(ctx); err != nil {
			return err
		}
	}
	return i.markInstalled()
}

// checkInPlace checks an install in place before anything changes and returns the disk that the
// node booted from. It refuses a request that is not valid or has no identity or root hash, a node
// that is already installed, and a system disk other than the one the node booted from.
func (i *Installer) checkInPlace(req Request, rootHash []byte) (storage.BlockDisk, error) {
	if err := req.validate(); err != nil {
		return storage.BlockDisk{}, err
	}
	if len(req.Config.Identity) == 0 {
		return storage.BlockDisk{}, errors.New("no identity")
	}
	if len(rootHash) == 0 {
		return storage.BlockDisk{}, errors.New("the request names no root hash of the image the node boots, whose config slot the install writes")
	}
	if installed, err := installstate.Installed(i.StateDir); err != nil {
		return storage.BlockDisk{}, err
	} else if installed {
		return storage.BlockDisk{}, errors.New("the node is installed already")
	}
	boot, err := i.Host.ResolvePath(i.BootDisk)
	if err != nil {
		return storage.BlockDisk{}, fmt.Errorf("find the disk the node booted from: %w", err)
	}
	ref := req.Section.Disks[storage.SystemDisk].Ref
	system, err := i.Host.Resolve(ref)
	if err != nil {
		return storage.BlockDisk{}, fmt.Errorf("resolve the system disk %s: %w", ref, err)
	}
	if system.Name != boot.Name {
		return storage.BlockDisk{}, fmt.Errorf("the config places the system on %s, but the node runs from %s; install it with the installer instead", system, boot)
	}
	return boot, nil
}

// installOn runs the steps on disk that both kinds of install share: STATE, the node's volumes, the
// fallback key, and the config slot with the identity for the image with rootHash. defs are the
// image's repart definitions of the system region.
//
// The config was already checked. In place, this was done by the running image, or by the checker
// of the image that chalkd placed in the inactive slot. From the installer, it was done by the
// image's checker from the store in slot A.
func (i *Installer) installOn(ctx context.Context, disk storage.BlockDisk, defs map[string]string, req Request, rootHash []byte) error {
	state, err := i.openState(ctx, disk, defs, req.Section.Encryption)
	if err != nil {
		return err
	}
	st := i.storage(disk)
	pins, err := i.applyStorage(ctx, st, req.Section)
	if err != nil {
		return err
	}
	if err := i.enrollFallback(ctx, st, disk, req, pins, state); err != nil {
		return err
	}
	if err := st.RecordSection(req.Section); err != nil {
		return err
	}
	return i.writeIdentity(req, rootHash)
}

// applyStorage creates the node's volumes on its disks. It fails unless every disk accepts its
// volumes.
func (i *Installer) applyStorage(ctx context.Context, st *node.Storage, section storage.Section) (storage.Pins, error) {
	if err := i.change("apply the storage section"); err != nil {
		return storage.Pins{}, err
	}
	return st.ApplyAll(ctx, section)
}

// enrollFallback adds the fallback keyslot to STATE, on the device state, and to every encrypted
// volume. It does nothing if the node has no fallback.
func (i *Installer) enrollFallback(ctx context.Context, st *node.Storage, disk storage.BlockDisk, req Request, pins storage.Pins, state string) error {
	if req.Section.Fallback == storage.FallbackNone {
		return nil
	}
	devices, err := i.encryptedDevices(ctx, disk, req.Section, pins, state)
	if err != nil {
		return err
	}
	if err := i.change("enroll the fallback key"); err != nil {
		return err
	}
	return st.Enroll(ctx, devices, req.FallbackSecret)
}

// encryptedDevices lists the LUKS devices that get the fallback keyslot: STATE first, then the
// encrypted volumes in the order of EncryptedVolumes. Volumes on the system disk are looked up in
// the disk's partition table. udev's boot disk links do not lead to an installer's target, and a
// disk of an earlier install of the node may have the same PARTUUID.
func (i *Installer) encryptedDevices(ctx context.Context, disk storage.BlockDisk, section storage.Section, pins storage.Pins, state string) ([]node.EncryptedVolume, error) {
	table, err := i.readTable(ctx, disk.Device)
	if err != nil {
		return nil, err
	}
	devices, err := node.EncryptedVolumes(section, pins, slices.Collect(maps.Keys(section.Volumes)), func(label string) (string, error) {
		p, err := table.find(label)
		return p.Node, err
	}, false)
	if err != nil {
		return nil, err
	}
	if section.Encryption == storage.EncryptionTPM2 {
		devices = append([]node.EncryptedVolume{{Name: stateLabel, Device: state}}, devices...)
	}
	return devices, nil
}

// storage returns the node's storage on the disk, to open and change its volumes.
func (i *Installer) storage(disk storage.BlockDisk) *node.Storage {
	return &node.Storage{
		Run:        i.Run,
		Host:       i.Host,
		Ops:        i.Ops,
		StateDir:   i.StateDir,
		BootDisk:   disk.Device,
		StatusFile: filepath.Join(i.WorkDir, "storage-status.json"),
	}
}

// slotWriter returns a writer for the target's store slots.
func (i *Installer) slotWriter(target storage.BlockDisk) *storeslot.Writer {
	return &storeslot.Writer{Run: i.Run, Disk: target.Device, OpenPartition: i.OpenPartition, Change: i.Change}
}
