package lab

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// ChalkdPort is chalkd's port in the guest.
const ChalkdPort = 50000

// Lab is a lab cluster as recorded in its state directory. It has a VM for each node. A switch
// connects the VMs, and ports on 127.0.0.1 lead to chalkd and the API servers.
type Lab struct {
	// Dir is the lab's state directory. ReadLab sets it. It is not stored in lab.json.
	Dir string `json:"-"`
	// Name is the lab file's metadata.name. The state directory has the same name.
	Name string `json:"name"`
	// FirmwareCode is the OVMF code for every VM. FirmwareVars is the initial variable store of
	// each VM, with the lab's Secure Boot keys enrolled.
	FirmwareCode  string         `json:"firmwareCode"`
	FirmwareVars  string         `json:"firmwareVars"`
	Nodes         []Node         `json:"nodes"`
	GuestForwards []GuestForward `json:"guestForwards,omitempty"`
}

// Node is a node of a lab and its VM.
type Node struct {
	Name string `json:"name"`
	// Image is the image from which the node's first disk was made. It is an absolute path of an
	// image directory, or a reference in a registry by digest, repository@sha256:….
	Image string `json:"image"`
	// MAC is the address of the VM's network interface on the lab network.
	MAC      string `json:"mac"`
	MemoryMB int    `json:"memoryMB"`
	CPUs     int    `json:"cpus"`
	// Disks are the VM's disks. The first is backed by the node's image, and the others are empty
	// at first.
	Disks []Disk `json:"disks"`
	// ChalkdPort is the port on 127.0.0.1 that leads to the node's chalkd.
	ChalkdPort int `json:"chalkdPort"`
	// Forwards are further ports of the node that the host can reach on 127.0.0.1, from the lab
	// file.
	Forwards []Forward `json:"forwards,omitempty"`
}

// Disk is a disk of a lab's VM. It has a size in the format of qemu-img, and the serial number that
// the VM sees, which may be empty.
type Disk struct {
	Size   string `json:"size"`
	Serial string `json:"serial,omitempty"`
}

// DiskPath returns the path of disk i of a node's VM in the lab's state directory.
func (l *Lab) DiskPath(n Node, i int) string {
	if i == 0 {
		return filepath.Join(l.Dir, n.Name, "disk.qcow2")
	}
	return filepath.Join(l.Dir, n.Name, fmt.Sprintf("disk%d.qcow2", i))
}

const labFile = "lab.json"

// StateRoot returns the directory with the state of all labs: $XDG_STATE_HOME/chalklab, or
// ~/.local/state/chalklab.
func StateRoot() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find the state directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("XDG_STATE_HOME is %q, not an absolute path", base)
	}
	return filepath.Join(base, "chalklab"), nil
}

// namePattern is the pattern for a lab file's metadata.name. A matching name is always a single
// path element.
var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// StateDir returns the state directory of the lab with the name. It must not be a symbolic link.
func StateDir(name string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", fmt.Errorf("%q is not a lab's name: lower-case letters, digits, '-' and '.', starting and ending with a letter or digit", name)
	}
	root, err := StateRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, name)
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symbolic link, not a lab's state directory", dir)
	}
	return dir, nil
}

// ReadLab reads the lab in a state directory.
func ReadLab(dir string) (*Lab, error) {
	data, err := os.ReadFile(filepath.Join(dir, labFile))
	if err != nil {
		return nil, err
	}
	l := &Lab{Dir: dir}
	if err := json.Unmarshal(data, l); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Join(dir, labFile), err)
	}
	return l, nil
}

// destroyedPrefix starts the name to which a lab's state directory is renamed in the state root
// before it is removed.
const destroyedPrefix = ".destroyed-"

// Remove removes a lab's state directory. It renames the directory first. If the removal then
// fails, nothing is left under the lab's name, a new lab can use it, and RemoveDestroyed removes
// the rest later.
func Remove(dir string) error {
	tomb := filepath.Join(filepath.Dir(dir), destroyedPrefix+filepath.Base(dir)+"-"+rand.Text())
	if err := renameNoReplace(dir, tomb); err != nil {
		return err
	}
	if err := os.RemoveAll(tomb); err != nil {
		return fmt.Errorf("the lab is gone from its name, and the next create or destroy removes the rest: %w", err)
	}
	return nil
}

// renameNoReplace renames oldpath to newpath, which must not exist. If the file system does not
// support RENAME_NOREPLACE, it checks newpath first and then renames normally.
func renameNoReplace(oldpath, newpath string) error {
	err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE)
	if noReplaceUnsupported(err) {
		if _, err := os.Lstat(newpath); !errors.Is(err, os.ErrNotExist) {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrExist}
		}
		return os.Rename(oldpath, newpath)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// noReplaceUnsupported reports whether renameat2 failed because the file system or the kernel does
// not support RENAME_NOREPLACE.
func noReplaceUnsupported(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)
}

// RemoveDestroyed removes what is left in the state root from failed removals of labs.
func RemoveDestroyed() error {
	root, err := StateRoot()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), destroyedPrefix) {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Write writes the lab to its state directory.
func (l *Lab) Write() error {
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(l.Dir, labFile), append(data, '\n'), 0o600)
}

// Node returns the lab's node with the name.
func (l *Lab) Node(name string) (Node, error) {
	for _, n := range l.Nodes {
		if n.Name == name {
			return n, nil
		}
	}
	return Node{}, fmt.Errorf("the lab %s has no node %s; its nodes are %v", l.Name, name, l.NodeNames())
}

// VMConfig returns the configuration of a node's VM. Its disks, firmware variables, TPM state and
// console log are in the node's directory in the state directory. The sockets of the switch are in
// the directory switch.
func (l *Lab) VMConfig(n Node) VMConfig {
	forwards := append([]Forward{{Host: n.ChalkdPort, Guest: ChalkdPort}}, n.Forwards...)
	return VMConfig{
		Name:          n.Name,
		Dir:           filepath.Join(l.Dir, n.Name),
		FirmwareCode:  l.FirmwareCode,
		FirmwareVars:  l.FirmwareVars,
		Disks:         l.vmDisks(n),
		MemoryMB:      n.MemoryMB,
		CPUs:          n.CPUs,
		TPM:           true,
		Forwards:      forwards,
		GuestForwards: l.GuestForwards,
		Switch:        filepath.Join(l.Dir, "switch"),
		MAC:           n.MAC,
		GuestAgent:    true,
	}
}

// vmDisks returns the disks of a node's VM.
func (l *Lab) vmDisks(n Node) []VMDisk {
	var disks []VMDisk
	for i, d := range n.Disks {
		disks = append(disks, VMDisk{Path: l.DiskPath(n, i), Serial: d.Serial})
	}
	return disks
}

// Running reports whether the VM with the configuration is running.
func Running(c VMConfig) bool {
	_, ok := runningPID(c.pidPath(), c.Dir)
	return ok
}

// socketPaths returns the paths of a lab's Unix sockets. Each can have at most 107 bytes.
func (l *Lab) socketPaths() []string {
	// A VM's side of the switch is a socket with its PID and a counter as the name.
	paths := []string{filepath.Join(l.Dir, "switch", "ctl"), filepath.Join(l.Dir, "switch", ".0000000-00000")}
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		paths = append(paths, c.qmpPath(), c.GuestAgentSocket(), filepath.Join(c.tpmDir(), "swtpm.sock"))
	}
	return paths
}

// CheckSockets returns an error if the path of one of the lab's sockets is too long for a Unix
// socket.
func (l *Lab) CheckSockets() error {
	for _, p := range l.socketPaths() {
		if len(p) > 107 {
			return errors.New("the lab's sockets, such as " + p + ", would be longer than a Unix socket's path may be; set XDG_STATE_HOME to a shorter directory")
		}
	}
	return nil
}

// NodeNames returns the names of the lab's nodes, in their order.
func (l *Lab) NodeNames() []string {
	var names []string
	for _, n := range l.Nodes {
		names = append(names, n.Name)
	}
	return names
}

// Stopped returns the names of the lab's nodes whose VMs are not running.
func (l *Lab) Stopped() []string {
	var stopped []string
	for _, n := range l.Nodes {
		if !Running(l.VMConfig(n)) {
			stopped = append(stopped, n.Name)
		}
	}
	return stopped
}
