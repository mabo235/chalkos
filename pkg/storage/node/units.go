package node

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Units is the output of the generator: the unit files by name, the volume that each unit belongs
// to, and the units that each target wants.
type Units struct {
	files  map[string]string
	owners map[string]string
	wants  map[string][]string
}

// Generate builds the units for every volume except VAR, which the initrd mounts. An encrypted
// volume gets a cryptsetup service, and a formatted one a mount or swap unit. Each of ExecPaths at
// which no volume is mounted gets a bind mount. Targets only want these units, so a missing disk
// does not stop the boot.
func (s *Storage) Generate(cryptsetup string) (Units, error) {
	units := Units{files: map[string]string{}, owners: map[string]string{}, wants: map[string][]string{}}
	mounted, err := s.volumeUnits(units, cryptsetup)
	if err != nil {
		return units, err
	}
	for _, path := range slices.Sorted(maps.Keys(s.ExecPaths)) {
		if !mounted[path] {
			units.write(escapePath(path)+".mount", "local-fs.target", execPathUnit(path, s.ExecPaths[path]))
		}
	}
	return units, nil
}

// volumeUnits adds the units of the volumes in the recorded section, if there is one. It returns
// the mount points for which it wrote mount units.
func (s *Storage) volumeUnits(units Units, cryptsetup string) (map[string]bool, error) {
	mounted := map[string]bool{}
	section, err := storage.ReadSection(s.SectionFile())
	if errors.Is(err, fs.ErrNotExist) {
		return mounted, nil
	}
	if err != nil {
		return nil, err
	}
	pins, err := storage.ReadPins(s.PinsFile())
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(section.Volumes))
	for name := range section.Volumes {
		if name != storage.VarVolume {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		v := section.Volumes[name]
		uuid := pins.Disks[v.Disk].Partitions[name]
		if uuid == "" {
			log.Printf("volume %s has no partition yet; no units written", name)
			continue
		}
		dev := storage.PartUUIDPath(uuid)
		// Another disk with a copy of the system disk has the same PARTUUIDs. These links are only
		// for the partitions of the boot disk.
		if v.Disk == storage.SystemDisk {
			dev = filepath.Join(s.BootPartitions, v.Label)
		}
		source, cryptUnit := dev, ""
		if v.Encryption == storage.EncryptionTPM2 {
			cryptUnit = "systemd-cryptsetup@" + strs.UnitEscape(name) + ".service"
			if err := units.add(name, cryptUnit, "cryptsetup.target", cryptsetupUnit(name, dev, cryptsetup, section.Fallback != storage.FallbackNone)); err != nil {
				return nil, err
			}
			source = hostops.Mapper(name)
		}
		switch {
		case v.Format == "swap":
			err = units.add(name, escapePath(source)+".swap", "swap.target", swapUnit(name, source, cryptUnit))
		case v.Format != "" && v.MountPoint != "":
			err = units.add(name, escapePath(v.MountPoint)+".mount", "local-fs.target", mountUnit(name, source, v, s.mountOptions(v), cryptUnit))
			mounted[v.MountPoint] = true
		}
		if err != nil {
			return nil, err
		}
	}
	return mounted, nil
}

// mountOptions returns a volume's mount options. If it is mounted at an exec path, they are the
// options of that path. Otherwise they are DataOptions, with exec if the volume asks for it.
func (s *Storage) mountOptions(v storage.Volume) string {
	if options, ok := s.ExecPaths[v.MountPoint]; ok {
		return options
	}
	if v.Exec {
		return "exec,nosuid,nodev"
	}
	return DataOptions
}

// add adds a unit of a volume. It refuses a name that another volume already uses, because one unit
// would silently replace the other. This happens if two volumes have the same mount point.
func (u Units) add(volume, name, wantedBy, content string) error {
	if other, ok := u.owners[name]; ok {
		return fmt.Errorf("volumes %s and %s both need the unit %s", other, volume, name)
	}
	u.owners[name] = volume
	u.write(name, wantedBy, content)
	return nil
}

// write adds the unit and makes the target want it.
func (u Units) write(name, wantedBy, content string) {
	u.files[name] = content
	u.wants[wantedBy] = append(u.wants[wantedBy], name)
}

func (u Units) Write(dir string) error {
	for name, content := range u.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	for target, units := range u.wants {
		wantsDir := filepath.Join(dir, target+".wants")
		if err := os.MkdirAll(wantsDir, 0o755); err != nil {
			return err
		}
		for _, unit := range units {
			if err := os.Symlink("../"+unit, filepath.Join(wantsDir, unit)); err != nil {
				return err
			}
		}
	}
	return nil
}

const header = "# Written by chalkos-storage from /state/storage.\n"

func deviceUnit(path string) string { return escapePath(path) + ".device" }

// cryptsetupUnit returns a unit that unlocks a volume with its TPM2 key. The unit is ordered after
// tpm2.target, which systemd reaches once a TPM reported by the firmware is usable. It does not
// pull the target in, because a node without a TPM would then wait for a device that never appears.
func cryptsetupUnit(name, dev, cryptsetup string, prompt bool) string {
	options := hostops.LUKSOptions{Prompt: prompt}.String()
	return header + fmt.Sprintf(`[Unit]
Description=Unlock chalkos volume %[1]s
DefaultDependencies=no
IgnoreOnIsolate=true
BindsTo=%[2]s
After=%[2]s cryptsetup-pre.target systemd-udevd-kernel.socket tpm2.target
Before=umount.target
Conflicts=umount.target

[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutSec=infinity
KeyringMode=shared
OOMScoreAdjust=500
ExecStart=%[3]s attach '%[1]s' '%[4]s' '-' '%[5]s'
ExecStop=%[3]s detach '%[1]s'
`, name, deviceUnit(dev), cryptsetup, dev, options)
}

func requires(cryptUnit string) string {
	if cryptUnit == "" {
		return ""
	}
	return "Requires=" + cryptUnit + "\nAfter=" + cryptUnit + "\n"
}

func mountUnit(name, source string, v storage.Volume, options, cryptUnit string) string {
	return header + fmt.Sprintf(`[Unit]
Description=chalkos volume %s
After=local-fs-pre.target
%sWants=systemd-growfs@%s.service

[Mount]
What=%s
Where=%s
Type=%s
Options=nofail,%s
`, name, requires(cryptUnit), escapePath(v.MountPoint), source, v.MountPoint, v.Format, options)
}

// execPathUnit returns a unit that mounts path onto itself with options that allow programs to run
// from it. A bind mount keeps the flags of the original mount, such as VAR's noexec, unless it gets
// its own. systemd creates path and orders the unit after the mounts of its parent directories.
func execPathUnit(path, options string) string {
	return header + fmt.Sprintf(`[Unit]
Description=Allow running programs from %[1]s

[Mount]
What=%[1]s
Where=%[1]s
Type=none
Options=bind,%[2]s
`, path, options)
}

func swapUnit(name, source, cryptUnit string) string {
	return header + fmt.Sprintf(`[Unit]
Description=chalkos swap volume %s
%s
[Swap]
What=%s
Options=nofail
`, name, requires(cryptUnit), source)
}

// Of returns the names of a volume's units, in the order they start.
func (u Units) Of(volume string) []string {
	var names []string
	for name, owner := range u.owners {
		if owner == volume {
			names = append(names, name)
		}
	}
	// A volume's cryptsetup service starts before its mount or swap unit.
	slices.SortFunc(names, func(a, b string) int {
		ca, cb := strings.HasPrefix(a, "systemd-cryptsetup@"), strings.HasPrefix(b, "systemd-cryptsetup@")
		if ca != cb {
			if ca {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	return names
}
