// Package hostopstest provides a fake hostops.Ops for tests.
package hostopstest

import (
	"context"
	"strings"
	"sync"

	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Fake records the host's mounts and device-mapper volumes in maps. Each operation first runs its
// command on the runner of the embedded Tools, which records it and may make it fail. If the
// command succeeds, the maps change as the real tool would change the host. Fake is safe for
// concurrent use.
type Fake struct {
	hostops.Tools

	mu sync.Mutex
	// mounts maps each directory to the source mounted there.
	mounts map[string]string
	// mappers maps each open device-mapper volume to its device.
	mappers map[string]string
	// OnMount, if set, is called for each mount whose command succeeded, before the mount is
	// recorded. Its error makes the mount fail.
	OnMount func(source, dir, options string) error
	// OnUnmount, if set, is called for each unmount of a mounted directory whose command succeeded,
	// before the mount is removed. Its error makes the unmount fail.
	OnUnmount func(dir string) error
}

// New returns a fake with no mounts and no open volumes. It runs its commands on run.
func New(run tool.Runner) *Fake {
	return &Fake{Tools: hostops.Tools{Run: run}, mounts: map[string]string{}, mappers: map[string]string{}}
}

// SetMounted records source as mounted at dir.
func (f *Fake) SetMounted(source, dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mounts[dir] = source
}

// SetMapped records the device-mapper volume name as open on dev.
func (f *Fake) SetMapped(name, dev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappers[name] = dev
}

// Backing returns the device behind the device-mapper volume name, and whether the volume is open.
func (f *Fake) Backing(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dev, ok := f.mappers[name]
	return dev, ok
}

// Holds reports whether a device whose name starts with dev is mounted or is behind an open
// device-mapper volume. Such a device may be a partition of the disk dev.
func (f *Fake) Holds(dev string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, src := range f.mounts {
		if strings.HasPrefix(src, dev) {
			return true
		}
	}
	for _, backing := range f.mappers {
		if strings.HasPrefix(backing, dev) {
			return true
		}
	}
	return false
}

// Mount fails for a device-mapper volume that is not open, as mount does.
func (f *Fake) Mount(ctx context.Context, source, dir, fsType, options string) error {
	if err := f.Tools.Mount(ctx, source, dir, fsType, options); err != nil {
		return err
	}
	if name, ok := strings.CutPrefix(source, hostops.Mapper("")); ok && !f.Mapped(name) {
		return &tool.Error{Command: "mount", Code: 32, Stderr: "mount: " + dir + ": special device " + source + " does not exist."}
	}
	if f.OnMount != nil {
		if err := f.OnMount(source, dir, options); err != nil {
			return err
		}
	}
	f.SetMounted(source, dir)
	return nil
}

// Unmount fails if nothing is mounted at the directory, as umount does.
func (f *Fake) Unmount(ctx context.Context, dir string) error {
	if err := f.Tools.Unmount(ctx, dir); err != nil {
		return err
	}
	if ok, _ := f.Mounted(dir); !ok {
		return &tool.Error{Command: "umount", Code: 32, Stderr: "umount: " + dir + ": not mounted."}
	}
	if f.OnUnmount != nil {
		if err := f.OnUnmount(dir); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.mounts, dir)
	return nil
}

func (f *Fake) Mounted(dir string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.mounts[dir]
	return ok, nil
}

func (f *Fake) Mapped(name string) bool {
	_, ok := f.Backing(name)
	return ok
}

func (f *Fake) AttachLUKS(ctx context.Context, name, dev string, o hostops.LUKSOptions) error {
	if err := f.Tools.AttachLUKS(ctx, name, dev, o); err != nil {
		return err
	}
	f.SetMapped(name, dev)
	return nil
}

// DetachLUKS succeeds for a volume that is not open, as systemd-cryptsetup does. It fails for a
// volume that is still mounted.
func (f *Fake) DetachLUKS(ctx context.Context, name string) error {
	if err := f.Tools.DetachLUKS(ctx, name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.busy("systemd-cryptsetup", name); err != nil {
		return err
	}
	delete(f.mappers, name)
	return nil
}

// busy returns the error of command if the volume name is still mounted when it is closed. The
// caller must hold f.mu.
func (f *Fake) busy(command, name string) error {
	for dir, src := range f.mounts {
		if src == hostops.Mapper(name) {
			return &tool.Error{Command: command, Code: 5, Stderr: "Device " + name + " is still in use (mounted at " + dir + ")."}
		}
	}
	return nil
}

// OpenVerity records the data device as the device behind the volume.
func (f *Fake) OpenVerity(ctx context.Context, name, data, hash string, rootHash []byte) error {
	if err := f.Tools.OpenVerity(ctx, name, data, hash, rootHash); err != nil {
		return err
	}
	f.SetMapped(name, data)
	return nil
}

// CloseVerity fails for a volume that is not open or still mounted, as veritysetup does.
func (f *Fake) CloseVerity(ctx context.Context, name string) error {
	if err := f.Tools.CloseVerity(ctx, name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.mappers[name]; !ok {
		return &tool.Error{Command: "veritysetup", Code: 4, Stderr: "Device " + name + " is not active."}
	}
	if err := f.busy("veritysetup", name); err != nil {
		return err
	}
	delete(f.mappers, name)
	return nil
}
