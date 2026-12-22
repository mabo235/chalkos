package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/repartdef"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/node"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

const (
	stateLabel      = repartdef.StateLabel
	stateMapperName = "state"
)

// closeState unmounts STATE from StateDir and closes its LUKS device. In place, this is the STATE
// that the node booted with, which can then be created again. From the installer, it is the
// target's, and the target disk is then free again. It is no error if STATE is not mounted or not
// open.
func (i *Installer) closeState(ctx context.Context) error {
	return hostops.Release(ctx, i.Ops, "STATE", i.StateDir, stateMapperName, i.Ops.DetachLUKS)
}

// prepareState makes the disk's STATE match the node's encryption policy. If it does not match, it
// is deleted and created again. It has no data then, because the node is not installed yet.
func (i *Installer) prepareState(ctx context.Context, disk storage.BlockDisk, defs map[string]string, policy string) error {
	table, err := i.readTable(ctx, disk.Device)
	if err != nil {
		return err
	}
	want := hostops.ContentExt4
	if policy == storage.EncryptionTPM2 {
		want = hostops.ContentLUKS
	}
	if state, err := table.find(stateLabel); err == nil {
		found, err := hostops.Content(ctx, i.Run, state.Node)
		if err != nil {
			return err
		}
		if found == want {
			return nil
		}
		log.Printf("STATE holds %q, but the node's encryption policy is %s; creating it again", found, policy)
		if _, err := i.sfdisk(disk.Device).Exec(ctx, "--delete", disk.Device, strconv.Itoa(state.Number)); err != nil {
			return fmt.Errorf("delete STATE: %w", err)
		}
	} else if !errors.Is(err, errNotFound) {
		return err
	}

	if err := i.createSystemRegion(ctx, disk.Device, defs, policy); err != nil {
		return fmt.Errorf("create the system region on %s: %w", disk.Device, err)
	}
	return nil
}

// checkState refuses a target whose STATE belongs to an installed node or to another machine, which
// means that it has the installed marker or cannot be opened with this machine's TPM. A STATE
// without a file system can be installed over. checkState reports whether STATE has a config slot.
// An earlier attempt writes this once the image's checker accepted its config.
func (i *Installer) checkState(ctx context.Context, target storage.BlockDisk, table partitionTable) (bool, error) {
	state, err := table.find(stateLabel)
	if err != nil {
		return false, err
	}
	found, err := hostops.Content(ctx, i.Run, state.Node)
	if err != nil {
		return false, err
	}
	switch found {
	case "":
		return false, nil
	case hostops.ContentLUKS, hostops.ContentExt4:
	default:
		return false, fmt.Errorf("STATE on the target disk %s holds %q; pass --wipe-disk to replace it", target, found)
	}
	if err := i.openStateReadOnly(ctx, state.Node, found == hostops.ContentLUKS); err != nil {
		return false, fmt.Errorf("STATE on the target disk %s does not open on this machine, so it belongs to another node: %w; pass --wipe-disk to replace it", target, err)
	}
	installed, err := installstate.Installed(i.StateDir)
	var slots []os.DirEntry
	if err == nil {
		slots, err = os.ReadDir(filepath.Join(i.StateDir, installstate.ConfigDir))
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if cerr := i.closeState(ctx); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if installed {
		return false, fmt.Errorf("the target disk %s holds an installed node; pass --wipe-disk to replace it", target)
	}
	return len(slots) > 0, nil
}

// openStateReadOnly opens STATE for reading without writing to the disk. LUKS is attached read-only
// and only with the TPM. The file system is not checked, and it is mounted read-only without
// replaying its journal.
func (i *Installer) openStateReadOnly(ctx context.Context, dev string, luks bool) error {
	source := dev
	if luks {
		if err := i.Ops.AttachLUKS(ctx, stateMapperName, dev, hostops.LUKSOptions{ReadOnly: true}); err != nil {
			return err
		}
		source = hostops.Mapper(stateMapperName)
	}
	if err := os.MkdirAll(i.StateDir, 0o755); err != nil {
		return err
	}
	return i.Ops.Mount(ctx, source, i.StateDir, "ext4", "ro,noload")
}

// markInstalled writes the installed marker to STATE as the last step. Without the marker the node
// is not installed, and the install can run again.
func (i *Installer) markInstalled() error {
	if err := i.change("mark the node installed"); err != nil {
		return err
	}
	return installstate.MarkInstalled(i.StateDir, i.Now())
}

// openState makes the disk's STATE match the encryption policy, opens it and mounts it at StateDir.
// It returns the device of STATE.
func (i *Installer) openState(ctx context.Context, disk storage.BlockDisk, defs map[string]string, policy string) (string, error) {
	if err := i.prepareState(ctx, disk, defs, policy); err != nil {
		return "", err
	}
	table, err := i.readTable(ctx, disk.Device)
	if err != nil {
		return "", err
	}
	state, err := table.find(stateLabel)
	if err != nil {
		return "", err
	}
	if err := i.change("open STATE"); err != nil {
		return "", err
	}
	if err := i.storage(disk).Open(ctx, stateMapperName, state.Node, i.StateDir, node.OpenOptions{Encrypted: policy == storage.EncryptionTPM2}); err != nil {
		// prepareState keeps a STATE that matches the policy, so every retry finds the same one.
		// Only wiping the disk gives a new one.
		if errors.Is(err, node.ErrNotUnsealed) {
			return "", fmt.Errorf("%w; STATE was sealed on another machine or under other Secure Boot settings, so install the node from the installer with --wipe-disk to replace it", err)
		}
		return "", err
	}
	return state.Node, nil
}

// writeIdentity writes the node's own data to STATE: the files of installstate, the provenance
// record and the node's materials.
func (i *Installer) writeIdentity(req Request, rootHash []byte) error {
	if err := i.change("write the identity"); err != nil {
		return err
	}
	nodeFile, err := req.nodeFile()
	if err != nil {
		return err
	}
	if err := installstate.WriteIdentity(i.StateDir, installstate.Files{NodeFile: nodeFile, CA: req.CA, Trust: req.Trust, Fence: req.Fence, Config: req.Config}, rootHash); err != nil {
		return err
	}
	if len(req.Images) > 0 {
		if err := atomicfile.WriteFile(filepath.Join(i.StateDir, upgrade.ImagesRecord), req.Images, 0o644); err != nil {
			return err
		}
	}
	for _, write := range req.State {
		if err := write(i.StateDir); err != nil {
			return err
		}
	}
	return nil
}

// RemoveState deletes STATE from the disk that the node booted from. The node must not be
// installed. The next boot creates STATE again and seals it to the TPM with the measurements of
// that boot. This is needed after a change of the Secure Boot keys, which changes PCR 7, so that
// the TPM would no longer unseal the old STATE. A disk without STATE is not changed.
func (i *Installer) RemoveState(ctx context.Context) error {
	if installed, err := installstate.Installed(i.StateDir); err != nil {
		return err
	} else if installed {
		return errors.New("the node is installed")
	}
	boot, err := i.Host.ResolvePath(i.BootDisk)
	if err != nil {
		return fmt.Errorf("find the disk the node booted from: %w", err)
	}
	table, err := i.readTable(ctx, boot.Device)
	if err != nil {
		return err
	}
	state, err := table.find(stateLabel)
	if errors.Is(err, errNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := i.closeState(ctx); err != nil {
		return err
	}
	if _, err := i.sfdisk(boot.Device).Exec(ctx, "--delete", boot.Device, strconv.Itoa(state.Number)); err != nil {
		return fmt.Errorf("delete STATE: %w", err)
	}
	return nil
}
