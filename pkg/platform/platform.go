// Package platform tells chalkd whether its image runs on the container platform. A container
// shares the kernel of its host, so it cannot ask the kernel which store it runs and what the ID of
// its boot is. The package has the paths of the files with this information.
package platform

import "os"

const (
	// Cmdline is a file with the usrhash= of the store that the image runs. A node has it in its
	// kernel command line, but a container's /proc/cmdline is that of the host. The image's build
	// writes the file, and only the container platform has it.
	Cmdline = "/etc/chalkos/cmdline"
	// BootID is a file with the ID of the container's start, written by container-init. The
	// kernel's boot_id belongs to the host and stays the same when the container restarts.
	BootID = "/run/chalkos/boot-id"
)

// Container reports whether the image runs on the container platform.
func Container() bool { return exists(Cmdline) }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
