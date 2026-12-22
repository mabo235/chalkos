// Package containerinit is chalkd container-init, PID 1 of a container of the container platform.
// It does the part of nixos-init's work in a node's initrd that the container runtime does not do.
// Then it replaces itself with the image's systemd. It never runs a shell.
package containerinit

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// systemLink is the link to the image's NixOS system. The image's build creates it.
const systemLink = "/etc/chalkos/system"

// machineIDFile is the file on STATE with the node's machine ID. container-init binds it onto
// /etc/machine-id.
const machineIDFile = storage.StateDir + "/machine-id"

// Run runs chalkd container-init. It must be PID 1 of the container.
func Run() error {
	if pid := os.Getpid(); pid != 1 {
		return fmt.Errorf("container-init runs as the container's PID 1, not as PID %d", pid)
	}
	return initer{
		root:  "/",
		mount: func(source, target string, flags uintptr) error { return unix.Mount(source, target, "", flags, "") },
		exec:  syscall.Exec,
		newID: newBootID,
	}.run()
}

// initer has everything that container-init changes as fields, so that tests can run it as an
// unprivileged process. The files it reads and writes are below root. mounts has the container's
// own paths, without root.
type initer struct {
	root  string
	mount func(source, target string, flags uintptr) error
	exec  func(path string, argv, env []string) error
	newID func() (string, error)
}

func (i initer) at(path string) string { return filepath.Join(i.root, path) }

func (i initer) run() error {
	installed, err := installstate.Installed(i.at(storage.StateDir))
	if err != nil {
		return err
	}
	if !installed {
		return fmt.Errorf("%s holds no installed node: a container node starts installed, from the directory chalkctl node state writes, mounted at %s", storage.StateDir, storage.StateDir)
	}
	if err := i.ownCgroup(); err != nil {
		return err
	}
	if err := i.machineID(); err != nil {
		return err
	}
	system, err := os.Readlink(i.at(systemLink))
	if err != nil {
		return fmt.Errorf("find the image's system: %w", err)
	}
	id, err := i.newID()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(i.at(platform.BootID)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(i.at(platform.BootID), []byte(id+"\n"), 0o444); err != nil {
		return err
	}
	for _, link := range []string{"/run/current-system", "/run/booted-system"} {
		_ = os.Remove(i.at(link))
		if err := os.Symlink(system, i.at(link)); err != nil {
			return err
		}
	}
	for _, m := range mounts {
		if err := i.mount(m.source, m.target, m.flags); err != nil {
			return fmt.Errorf("mount %s: %w", m.target, err)
		}
	}
	// A privileged container sees the host's terminals and hardware watchdogs. A getty would run on
	// the host's tty1, and systemd's shutdown would arm the host's watchdog.
	for _, pattern := range []string{"/dev/tty[0-9]*", "/dev/watchdog*"} {
		devices, _ := filepath.Glob(i.at(pattern))
		for _, d := range devices {
			if err := os.Remove(d); err != nil {
				return err
			}
		}
	}
	systemd := "systemd/lib/systemd/systemd"
	return i.exec(filepath.Join(system, systemd), []string{filepath.Join("/run/current-system", systemd)}, os.Environ())
}

// ownCgroup returns an error if the container has no cgroup namespace of its own on cgroup v2,
// where /proc/self/cgroup reads 0::/. Without one, systemd would manage the host's cgroup tree.
func (i initer) ownCgroup() error {
	data, err := os.ReadFile(i.at("/proc/self/cgroup"))
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(string(data)); got != "0::/" {
		return fmt.Errorf("/proc/self/cgroup reads %q, not 0::/: the container needs a cgroup namespace of its own on cgroup v2; run it with --cgroupns=private", got)
	}
	return nil
}

// machineID writes the node's machine ID to STATE once, so that it stays the same across starts.
// The image's /etc/machine-id is empty. systemd would therefore create a new ID at each start, and
// journald would use a new directory in /var/log/journal each time.
func (i initer) machineID() error {
	if _, err := os.Stat(i.at(machineIDFile)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	return atomicfile.WriteFile(i.at(machineIDFile), []byte(hex.EncodeToString(b[:])+"\n"), 0o444)
}

// newBootID returns a random version 4 UUID, like the kernel's boot_id.
func newBootID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
