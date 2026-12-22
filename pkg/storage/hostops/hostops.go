// Package hostops mounts file systems, opens LUKS and dm-verity volumes and probes devices. The
// installer, upgrades and the storage setup use it. The command lines for mounting and opening are
// only in Tools.
package hostops

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Ops mounts file systems and opens and closes device-mapper volumes.
type Ops interface {
	// Mount mounts the file system of type fsType on source at dir. options are mount options
	// separated by commas, or empty.
	Mount(ctx context.Context, source, dir, fsType, options string) error
	Unmount(ctx context.Context, dir string) error
	// Mounted reports whether a file system is mounted at dir.
	Mounted(dir string) (bool, error)
	// Mapped reports whether the device-mapper volume called name is open.
	Mapped(name string) bool
	// AttachLUKS unlocks the LUKS device dev with its TPM2 key and opens it as the volume name.
	AttachLUKS(ctx context.Context, name, dev string, o LUKSOptions) error
	// DetachLUKS closes the LUKS volume name. It is not an error if the volume is not open.
	DetachLUKS(ctx context.Context, name string) error
	// OpenVerity opens the data device as the volume name with dm-verity. The hash tree on the hash
	// device and the root hash protect its content.
	OpenVerity(ctx context.Context, name, data, hash string, rootHash []byte) error
	CloseVerity(ctx context.Context, name string) error
}

// LUKSOptions are how systemd-cryptsetup unlocks a volume. It always tries the key from the TPM.
type LUKSOptions struct {
	// Prompt lets systemd-cryptsetup ask for the fallback key if the TPM does not unseal the
	// volume. Without it, only the TPM is tried.
	Prompt bool
	// ReadOnly attaches the volume read-only.
	ReadOnly bool
}

// String returns the options in the form that systemd-cryptsetup and crypttab use.
func (o LUKSOptions) String() string {
	options := "tpm2-device=auto"
	if !o.Prompt {
		options += ",headless=true"
	}
	if o.ReadOnly {
		options += ",read-only"
	}
	return options
}

// Mapper returns the device path of the device-mapper volume name.
func Mapper(name string) string { return "/dev/mapper/" + name }

// Tools runs the host's tools: mount, umount, systemd-cryptsetup and veritysetup.
type Tools struct {
	Run tool.Runner
	// MountInfo is the path of the mount table of the process's mount namespace.
	MountInfo string
	// DevRoot is the path of /dev.
	DevRoot string
}

// System returns Tools that run with run and use the running system's mount table and /dev.
func System(run tool.Runner) Tools {
	return Tools{Run: run, MountInfo: "/proc/self/mountinfo", DevRoot: "/dev"}
}

func (t Tools) Mount(ctx context.Context, source, dir, fsType, options string) error {
	args := []string{"-t", fsType}
	if options != "" {
		args = append(args, "-o", options)
	}
	_, err := tool.Run(ctx, t.Run, "mount", append(args, source, dir)...)
	return err
}

func (t Tools) Unmount(ctx context.Context, dir string) error {
	_, err := tool.Run(ctx, t.Run, "umount", dir)
	return err
}

func (t Tools) Mounted(dir string) (bool, error) {
	points, err := MountPoints(t.MountInfo)
	return points[dir], err
}

func (t Tools) Mapped(name string) bool {
	_, err := os.Stat(filepath.Join(t.DevRoot, "mapper", name))
	return err == nil
}

func (t Tools) AttachLUKS(ctx context.Context, name, dev string, o LUKSOptions) error {
	// "-" means no key file. The key comes from the TPM or from the prompt.
	_, err := tool.Run(ctx, t.Run, "systemd-cryptsetup", "attach", name, dev, "-", o.String())
	return err
}

func (t Tools) DetachLUKS(ctx context.Context, name string) error {
	_, err := tool.Run(ctx, t.Run, "systemd-cryptsetup", "detach", name)
	return err
}

func (t Tools) OpenVerity(ctx context.Context, name, data, hash string, rootHash []byte) error {
	_, err := tool.Run(ctx, t.Run, "veritysetup", "open", data, name, hash, hex.EncodeToString(rootHash))
	return err
}

func (t Tools) CloseVerity(ctx context.Context, name string) error {
	_, err := tool.Run(ctx, t.Run, "veritysetup", "close", name)
	return err
}

// MountPoints returns the mount points in a mountinfo file. The kernel writes a space, tab, newline
// or backslash in a path as an octal escape, which MountPoints decodes.
func MountPoints(mountInfo string) (map[string]bool, error) {
	data, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, err
	}
	points := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 4 {
			points[mountInfoEscapes.Replace(fields[4])] = true
		}
	}
	return points, nil
}

// mountInfoEscapes decodes the escapes in a path of a mountinfo file.
var mountInfoEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// Release cleans up what a crashed process may have left behind. It unmounts dir if a file system
// is mounted there, and then closes the device-mapper volume mapper with closeVolume if it is open.
// If mapper is empty, nothing is closed. what describes the volume in errors.
func Release(ctx context.Context, o Ops, what, dir, mapper string, closeVolume func(ctx context.Context, name string) error) error {
	mounted, err := o.Mounted(dir)
	if err != nil {
		return err
	}
	if mounted {
		if err := o.Unmount(ctx, dir); err != nil {
			// It may have been unmounted since the mount table was read.
			if still, merr := o.Mounted(dir); merr != nil || still {
				return fmt.Errorf("unmount %s: %w", what, err)
			}
		}
	}
	if mapper != "" && o.Mapped(mapper) {
		if err := closeVolume(ctx, mapper); err != nil {
			return fmt.Errorf("close %s: %w", what, err)
		}
	}
	return nil
}
