package node

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// unitNames is the systemd-cryptsetup path that Change and DeleteVolume pass to Generate. They use
// only the names of the units, so the path does not matter. systemd runs the generator itself.
const unitNames = "systemd-cryptsetup"

// internalError is a failure of the node itself, such as writing STATE or reloading systemd. Other
// errors are refusals caused by the node's disks or units.
type internalError struct{ error }

func (e internalError) Unwrap() error { return e.error }

// IsInternal reports whether an error of Change or DeleteVolume is a failure of the node itself. If
// not, it is a refusal caused by the node's disks or units.
func IsInternal(err error) bool {
	_, ok := errors.AsType[internalError](err)
	return ok
}

// ApplyAll applies the section as Apply does, but fails if any disk could not take its volumes. An
// install must create every volume that it records.
func (s *Storage) ApplyAll(ctx context.Context, section storage.Section) (storage.Pins, error) {
	return s.applyOn(ctx, section, section.DiskNames())
}

// applyOn applies the section as Apply does, but fails if one of the given disks could not take its
// volumes.
func (s *Storage) applyOn(ctx context.Context, section storage.Section, disks []string) (storage.Pins, error) {
	status := storage.Status{Disks: map[string]storage.DiskStatus{}}
	pins, err := s.Apply(ctx, section, &status)
	if err != nil {
		return storage.Pins{}, err
	}
	var problems []string
	for _, name := range slices.Sorted(slices.Values(disks)) {
		if e := status.Disks[name].Error; e != "" {
			problems = append(problems, fmt.Sprintf("disk %s: %s", name, e))
		}
	}
	if len(problems) > 0 {
		return storage.Pins{}, errors.New(strings.Join(problems, "; "))
	}
	return pins, nil
}

// RecordSection writes the section to SectionFile as the storage that the node applied. Callers do
// this only after the section's volumes exist and are enrolled, so that STATE never records a
// volume that is not on the disks. Every boot sets up the recorded section. chalkd compares a
// delivered section with it to find the changes still to make.
func (s *Storage) RecordSection(section storage.Section) error {
	return storage.WriteSection(s.SectionFile(), section)
}

// EncryptedVolume is the LUKS device of an encrypted volume.
type EncryptedVolume struct {
	Name, Device string
}

// EncryptedVolumes returns the devices of those of the named volumes that are encrypted. VAR comes
// first, the others follow in name order. For a volume on the system disk, partition returns the
// partition with its label. A volume on another disk is found by its PARTUUID in pins. If pins has
// none, the volume was not created. This is an error, unless skipUncreated is true, which leaves
// the volume out.
func EncryptedVolumes(section storage.Section, pins storage.Pins, names []string, partition func(label string) (string, error), skipUncreated bool) ([]EncryptedVolume, error) {
	names = slices.Clone(names)
	slices.SortFunc(names, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == storage.VarVolume:
			return -1
		case b == storage.VarVolume:
			return 1
		}
		return strings.Compare(a, b)
	})
	var devices []EncryptedVolume
	for _, name := range names {
		v, ok := section.Volumes[name]
		if !ok || v.Encryption != storage.EncryptionTPM2 {
			continue
		}
		if v.Disk == storage.SystemDisk {
			dev, err := partition(v.Label)
			if err != nil {
				return nil, fmt.Errorf("volume %s: %w", name, err)
			}
			devices = append(devices, EncryptedVolume{name, dev})
			continue
		}
		uuid := pins.Disks[v.Disk].Partitions[name]
		if uuid == "" {
			if skipUncreated {
				continue
			}
			return nil, fmt.Errorf("volume %s was not created", name)
		}
		devices = append(devices, EncryptedVolume{name, storage.PartUUIDPath(uuid)})
	}
	return devices, nil
}

// bootPartition returns udev's link to the partition with this label on the boot disk.
func (s *Storage) bootPartition(label string) (string, error) {
	return filepath.Join(s.BootPartitions, label), nil
}

// Enroll adds the fallback keyslot to each LUKS device in order. It unlocks the device with the
// TPM.
//   - The secret is passed only in the environment.
//   - Existing password slots are replaced, so repeated installs do not add more and more keyslots.
//   - TPM2 slots are never wiped.
func (s *Storage) Enroll(ctx context.Context, devices []EncryptedVolume, secret string) error {
	for _, v := range devices {
		name, dev := v.Name, v.Device
		found, err := hostops.Content(ctx, s.Run, dev)
		if err != nil {
			return err
		}
		if found != hostops.ContentLUKS {
			return fmt.Errorf("volume %s is meant to be encrypted, but %s holds %q instead of LUKS", name, dev, found)
		}
		if _, err := s.Run.Exec(ctx, tool.Cmd{Name: "systemd-cryptenroll", Args: []string{"--unlock-tpm2-device=auto", "--password", "--wipe-slot=password", dev}, Env: []string{"NEWPASSWORD=" + secret}}); err != nil {
			return fmt.Errorf("enroll the fallback key on %s: %w", name, err)
		}
	}
	return nil
}

// Change applies the additive changes from the recorded section to the delivered one:
//  1. repart creates and grows partitions, and new encrypted volumes get the fallback keyslot.
//     This must succeed only on disks with a changed volume or changed definitions.
//  2. The units of volumes with a new mount point are stopped. repart does not need this, so if
//     the disks refuse the change, the volumes are still mounted at the old mount point.
//  3. The section is recorded, systemd is reloaded and the units of new and moved volumes start.
//  4. Volumes that change between exec and noexec are remounted.
//
// An error is a failure of the node itself if IsInternal reports so. Otherwise it is a refusal.
func (s *Storage) Change(ctx context.Context, recorded, section storage.Section, secret string, changes []storage.Change) error {
	var added []string
	for name := range section.Volumes {
		if _, ok := recorded.Volumes[name]; !ok {
			added = append(added, name)
		}
	}
	slices.Sort(added)
	old, err := s.Generate(unitNames)
	if err != nil {
		return internalError{err}
	}
	var moved []string
	for _, c := range changes {
		if _, ok := recorded.Volumes[c.Volume]; ok && recorded.Volumes[c.Volume].MountPoint != section.Volumes[c.Volume].MountPoint {
			moved = append(moved, c.Volume)
		}
	}

	// A disk that no change affects may be missing or unusable, as at boot. The rules refuse
	// changes only to volumes on such a disk. If a disk's definitions change, for example by a
	// repart passthrough key, the disk must accept them before the section is recorded.
	var disks []string
	for name, d := range section.Disks {
		if old, ok := recorded.Disks[name]; !ok || !old.Equal(d) {
			disks = append(disks, name)
		}
	}
	for _, c := range changes {
		if !slices.Contains(disks, section.Volumes[c.Volume].Disk) {
			disks = append(disks, section.Volumes[c.Volume].Disk)
		}
	}
	pins, err := s.applyOn(ctx, section, disks)
	if err != nil {
		return err
	}
	if section.Fallback != storage.FallbackNone {
		devices, err := EncryptedVolumes(section, pins, added, s.bootPartition, false)
		if err != nil {
			return err
		}
		if err := s.Enroll(ctx, devices, secret); err != nil {
			return err
		}
	}
	var stopped []string
	for _, name := range moved {
		stopped = append(stopped, old.Of(name)...)
	}
	if err := s.stopUnits(ctx, stopped); err != nil {
		return err
	}
	// Recording may fail after storage.json was already replaced. chalkd then reads the new section
	// from now on, so the change continues, and Change returns the error at the end.
	var recordErr error
	if err := s.RecordSection(section); err != nil {
		if _, replaced := errors.AsType[*atomicfile.ReplacedError](err); replaced {
			recordErr = internalError{fmt.Errorf("the storage section is recorded, but syncing it failed: %w", err)}
		} else {
			err = fmt.Errorf("record the storage section: %w", err)
			// systemd still has the units of the recorded section, so starting them mounts the
			// volumes at the old mount points.
			if len(stopped) > 0 {
				if _, startErr := tool.Run(ctx, s.Run, "systemctl", append([]string{"start"}, stopped...)...); startErr != nil {
					err = errors.Join(err, fmt.Errorf("start the units of moved volumes again: %w", startErr))
				}
			}
			return internalError{err}
		}
	}
	if _, err := tool.Run(ctx, s.Run, "systemctl", "daemon-reload"); err != nil {
		return internalError{err}
	}
	units, err := s.Generate(unitNames)
	if err != nil {
		return internalError{err}
	}
	var start []string
	for _, name := range append(added, moved...) {
		start = append(start, units.Of(name)...)
	}
	if len(start) > 0 {
		if _, err := tool.Run(ctx, s.Run, "systemctl", append([]string{"start"}, start...)...); err != nil {
			return fmt.Errorf("start the units of new volumes: %w", err)
		}
	}
	// Reloading a mount unit remounts it with the unit's new options. If the unit is not active
	// because the disk is missing, the volume gets the options when it is next mounted.
	var remount []string
	for _, c := range changes {
		old, ok := recorded.Volumes[c.Volume]
		cur := section.Volumes[c.Volume]
		if ok && old.MountPoint == cur.MountPoint && old.Exec != cur.Exec {
			for _, unit := range units.Of(c.Volume) {
				if strings.HasSuffix(unit, ".mount") {
					remount = append(remount, unit)
				}
			}
		}
	}
	if len(remount) > 0 {
		if _, err := tool.Run(ctx, s.Run, "systemctl", append([]string{"try-reload-or-restart"}, remount...)...); err != nil {
			return fmt.Errorf("mount volumes again with their new options: %w", err)
		}
	}
	return recordErr
}

func (s *Storage) stopUnits(ctx context.Context, units []string) error {
	if len(units) == 0 {
		return nil
	}
	if _, err := tool.Run(ctx, s.Run, "systemctl", append([]string{"stop"}, units...)...); err != nil {
		return fmt.Errorf("stop %s: %w", strings.Join(units, ", "), err)
	}
	return nil
}

// DeleteVolume stops a volume's units, wipes its partition and deletes it. It first checks that the
// partition is on the volume's pinned disk and has the PARTUUID recorded for the volume. It
// resolves the link to the partition only once, so that the commands act on the partition that was
// checked. An error is a failure of the node itself if IsInternal reports so. Otherwise it is a
// refusal.
func (s *Storage) DeleteVolume(ctx context.Context, name string, v storage.Volume, pins storage.Pins) error {
	units, err := s.Generate(unitNames)
	if err != nil {
		return internalError{err}
	}
	pin, ok := pins.Disks[v.Disk]
	uuid := strings.ToLower(pin.Partitions[name])
	if !ok || uuid == "" {
		return fmt.Errorf("volume %s has no recorded partition", name)
	}
	var link, want string
	if v.Disk == storage.SystemDisk {
		link = filepath.Join(s.BootPartitions, v.Label)
		boot, err := s.Host.ResolvePath(s.BootDisk)
		if err != nil {
			return fmt.Errorf("find the boot disk: %w", err)
		}
		want = boot.Name
	} else {
		link = storage.PartUUIDPath(uuid)
		disk, found, err := s.Host.Find(pin.Identity)
		if err != nil || !found {
			return fmt.Errorf("the pinned disk of volume %s is missing", name)
		}
		want = disk.Name
	}
	disk, part, err := s.Host.PartitionOf(link)
	if err != nil {
		return fmt.Errorf("find the partition of volume %s: %w", name, err)
	}
	if disk != want {
		return fmt.Errorf("the partition of volume %s is on %s, not on its pinned disk %s; refusing to touch it", name, disk, want)
	}
	if part.UUID != uuid {
		return fmt.Errorf("%s has the PARTUUID %q, not the %s recorded for volume %s; refusing to touch it", part.Device, part.UUID, uuid, name)
	}
	stop := units.Of(name)
	slices.Reverse(stop)
	if err := s.stopUnits(ctx, stop); err != nil {
		return err
	}
	if _, err := tool.Run(ctx, s.Run, "wipefs", "--all", part.Device); err != nil {
		return internalError{fmt.Errorf("wipe volume %s: %w", name, err)}
	}
	sfdisk := gpt.Sfdisk{Run: s.Run, Disk: "/dev/" + disk}
	if _, err := sfdisk.Exec(ctx, "--delete", sfdisk.Disk, strconv.Itoa(part.Number)); err != nil {
		return internalError{fmt.Errorf("delete the partition of volume %s: %w", name, err)}
	}
	delete(pin.Partitions, name)
	pins.Disks[v.Disk] = pin
	if err := storage.WritePins(s.PinsFile(), pins); err != nil {
		return internalError{err}
	}
	return nil
}
