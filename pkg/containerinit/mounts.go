package containerinit

import (
	"slices"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// mount is one of container-init's mounts.
type mount struct {
	source, target string
	flags          uintptr
}

// hardened are flags that container-init's remounts must keep. In a user namespace, the kernel
// refuses a remount that drops flags set by the runtime.
const hardened = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC

// mounts are container-init's mounts, in order. Every remount is a bind remount, which only changes
// the container's own mount. A remount without MS_BIND would change the superblock, which the host
// shares for cgroup2, and for sysfs if the container uses the host's network namespace.
//   - /sys must be read-only. A writable /sys tells networkd that udev runs, and networkd would wait
//     for udev forever.
//   - A cgroup that the runtime mounts read-only is the container's own. systemd needs it writable.
//   - In a privileged container, /proc/sys is the host's. A unit that writes a global sysctl, such as
//     systemd's kernel.core_pattern, would change the host. /proc/sys is therefore read-only except
//     for net, which belongs to the container's network namespace. net must be bound second, or the
//     bind of /proc/sys would hide it.
//   - The host's SysRq trigger, interrupts, buses and file systems in /proc are read-only, as in an
//     unprivileged Docker container.
//   - Programs may only run from the store, as on a node. The runtime mounts STATE and VAR with exec,
//     so they are remounted noexec.
//   - /etc/machine-id is the node's machine ID on STATE. It is read-only like the image's root.
//   - / must be shared, because systemd needs this for the mounts of its units.
var mounts = slices.Concat(
	[]mount{
		{"", "/sys", unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY | hardened},
		{"", "/sys/fs/cgroup", unix.MS_BIND | unix.MS_REMOUNT | hardened},
	},
	bind("/proc/sys", unix.MS_RDONLY),
	bind("/proc/sys/net", 0),
	bind("/proc/sysrq-trigger", unix.MS_RDONLY),
	bind("/proc/irq", unix.MS_RDONLY),
	bind("/proc/bus", unix.MS_RDONLY),
	bind("/proc/fs", unix.MS_RDONLY),
	[]mount{
		{"", storage.StateDir, unix.MS_BIND | unix.MS_REMOUNT | hardened},
		{machineIDFile, "/etc/machine-id", unix.MS_BIND},
		{"", "/etc/machine-id", unix.MS_BIND | unix.MS_REMOUNT | hardened | unix.MS_RDONLY},
		{"", "/var", unix.MS_BIND | unix.MS_REMOUNT | hardened},
		{"", "/", unix.MS_REC | unix.MS_SHARED},
	},
)

// bind returns the mounts that bind path onto itself and remount the bind with flags.
func bind(path string, flags uintptr) []mount {
	return []mount{{path, path, unix.MS_BIND}, {"", path, unix.MS_BIND | unix.MS_REMOUNT | hardened | flags}}
}
