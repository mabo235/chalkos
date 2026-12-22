package lab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

// Switch is a vde_switch, an Ethernet switch in user space. It connects VMs without privileges, so
// it also works in the Nix build sandbox.
type Switch struct {
	*daemon
	// Dir has the switch's sockets, to which VMs attach.
	Dir string
}

// StartSwitch starts a switch with its sockets in dir and waits until VMs can attach. No other
// switch may use dir.
func StartSwitch(ctx context.Context, dir string) (*Switch, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, err
	}
	// Sockets left by an earlier switch, for example after a reboot of the host, would be mistaken
	// for those of this one.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	cmd := exec.Command("vde_switch", "--sock", dir, "--dirmode", "0700", "--nostdin", "--pidfile", dir+".pid")
	d, err := startDaemon(ctx, cmd, filepath.Join(dir, "ctl"), "")
	if err != nil {
		return nil, err
	}
	return &Switch{daemon: d, Dir: dir}, nil
}
