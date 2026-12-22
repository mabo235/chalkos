package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/repartdef"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// FromParts installs the node onto the target disk from the parts of the node's image. It continues
// an earlier interrupted attempt. The firmware finds nothing to boot on the target until the boot
// loader is written, so a partly installed node never boots.
//
// If the image's checker refuses the config, the target stays in this state, without any of the
// node's data on STATE. Another install of the image with a valid config continues from there.
func (i *Installer) FromParts(ctx context.Context, req PartsRequest) error {
	if err := req.validate(); err != nil {
		return err
	}
	if req.Check == nil {
		return errors.New("the request has no check of the config by the image")
	}
	h := req.Image
	if err := h.Validate(); err != nil {
		return fmt.Errorf("the image: %w", err)
	}
	if h.BootLoader.Size == 0 {
		return errors.New("the image brings no boot loader, which an install writes to the ESP")
	}
	if i.loader() == "" {
		return errors.New("chalkos builds no images for this machine's architecture")
	}
	if h.Architecture != i.Architecture {
		return fmt.Errorf("the image is built for %s, this machine for %s", h.Architecture, i.Architecture)
	}
	firmware, err := i.piFirmware(h.Platform)
	if err != nil {
		return fmt.Errorf("prepare firmware for %s from the installer's PIBOOT: %w", h.Platform, err)
	}
	l, err := repartdef.ParseLayout(req.SystemDefinitions, h.Architecture)
	if err != nil {
		return err
	}
	if err := fitsLayout(l, h); err != nil {
		return err
	}
	target, err := i.Host.Resolve(req.Target)
	if err != nil {
		return fmt.Errorf("resolve the target disk %s: %w", req.Target, err)
	}
	if err := i.refuseBootDisk(target); err != nil {
		return err
	}
	// If chalkd crashed during an install, the target's STATE, its ESP and the store in slot A may
	// still be in use.
	if err := i.closeState(ctx); err != nil {
		return err
	}
	if err := i.releaseESP(ctx); err != nil {
		return err
	}
	if err := i.releaseStore(ctx); err != nil {
		return err
	}
	// The following steps change the disk. A client that disconnects must not kill a tool while it
	// writes. Its stream ends, which stops the install between steps.
	ctx = context.WithoutCancel(ctx)
	err = i.fromParts(ctx, target, l, req, firmware)
	if err != nil {
		// Release the target, so that the install can run again.
		if cerr := i.closeState(ctx); cerr != nil {
			return fmt.Errorf("%w; releasing the target's STATE failed too: %v", err, cerr)
		}
	}
	return err
}

func (i *Installer) fromParts(ctx context.Context, target storage.BlockDisk, l repartdef.Layout, req PartsRequest, firmware []firmwareFile) error {
	h := req.Image
	fresh, err := i.classify(ctx, target, l, req)
	if err != nil {
		return err
	}
	if fresh {
		if err := i.wipe(ctx, target); err != nil {
			return err
		}
		if err := i.layOut(ctx, target, req.SystemDefinitions, req.Section.Encryption); err != nil {
			return err
		}
	} else if err := i.unboot(ctx, target); err != nil {
		return err
	}
	slots := i.slotWriter(target)
	parts, err := slots.ReadTable(ctx)
	if err != nil {
		return err
	}
	pairs, err := storeslot.StoreSlots(target.String(), parts)
	if err != nil {
		return err
	}
	if err := slots.WriteActive(ctx, pairs[0], h.Image, req.Parts); err != nil {
		return err
	}
	espPart, err := i.findESP(ctx, target)
	if err != nil {
		return err
	}
	loader, system, err := i.writeUKI(ctx, espPart, h, req.Parts)
	if err != nil {
		return err
	}
	checked, err := i.checkConfig(ctx, pairs[0], system, req)
	if err != nil {
		return err
	}
	req.Config, req.State = checked.Config, checked.State
	if err := i.installOn(ctx, target, req.SystemDefinitions, req.Request, h.RootHash); err != nil {
		return err
	}
	if err := i.writeBootLoader(ctx, espPart, loader, firmware); err != nil {
		return err
	}
	if err := i.addBootEntry(ctx, target); err != nil {
		return err
	}
	return i.markInstalled()
}

// checkConfig mounts the store in slot A through dm-verity and lets the image's checker check the
// node's config with req.Check. The storage section in the checker's identity must be the same as
// the one used to lay out the target. The installer had to do that with its own code, before the
// image could check the config.
//
// Every error says that the target cannot boot. If the sections differ, an installer built with the
// image is needed. It may lay out the target differently and then needs --wipe-disk.
func (i *Installer) checkConfig(ctx context.Context, slot storeslot.Slot, system string, req PartsRequest) (Checked, error) {
	const continues = "the target disk boots nothing, and an install of the image continues on it"
	var checked Checked
	err := upgrade.OpenStore(ctx, i.Ops, i.storeDir(), req.Image.RootHash, slot, system, func(st upgrade.Store) error {
		var err error
		checked, err = req.Check(ctx, st, st.Toplevel)
		return err
	})
	if err != nil {
		return Checked{}, fmt.Errorf("%w; %s", err, continues)
	}
	if len(checked.Config.Identity) == 0 {
		return Checked{}, fmt.Errorf("the image's checker gave no identity; %s", continues)
	}
	var id identity.Identity
	if err := json.Unmarshal(checked.Config.Identity, &id); err != nil {
		return Checked{}, fmt.Errorf("parse the identity the image's checker gave: %w; %s", err, continues)
	}
	if diff := sectionDifference(req.Section, id.Storage); len(diff) > 0 {
		return Checked{}, fmt.Errorf("the image translates the config's storage otherwise than the installer, which laid the target disk out by its own translation: they differ in %s; the target disk boots nothing; install the image with the installer built with it, with --wipe-disk if that installer refuses the disk's layout", strings.Join(diff, ", "))
	}
	return checked, nil
}

// sectionDifference lists the parts in which two storage sections differ: the encryption policy,
// the fallback, and disks and volumes by name. A part that is missing in one section and empty in
// the other does not count as different.
func sectionDifference(a, b storage.Section) []string {
	var diff []string
	if a.Encryption != b.Encryption {
		diff = append(diff, "the encryption policy")
	}
	if a.Fallback != b.Fallback {
		diff = append(diff, "the fallback")
	}
	for _, name := range slices.Sorted(maps.Keys(union(a.Disks, b.Disks))) {
		da, oka := a.Disks[name]
		db, okb := b.Disks[name]
		if oka != okb || !da.Equal(db) {
			diff = append(diff, "disk "+name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(union(a.Volumes, b.Volumes))) {
		va, oka := a.Volumes[name]
		vb, okb := b.Volumes[name]
		if oka != okb || va != vb {
			diff = append(diff, "volume "+name)
		}
	}
	return diff
}

// union returns the keys of both maps.
func union[V any](a, b map[string]V) map[string]bool {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	return keys
}

// storeDir returns the directory where the store in slot A is mounted while the image's checker
// runs.
func (i *Installer) storeDir() string { return filepath.Join(i.WorkDir, "store") }

// releaseStore unmounts the store in slot A and closes its dm-verity device, if chalkd crashed
// during a check. The target would otherwise still be in use.
func (i *Installer) releaseStore(ctx context.Context) error {
	return hostops.Release(ctx, i.Ops, "the checked store", i.storeDir(), upgrade.StoreMapping, i.Ops.CloseVerity)
}
