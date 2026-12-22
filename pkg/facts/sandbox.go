package facts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
)

// Sandbox runs command facts as transient units with the properties of command.Hardened. A unit has
// no network, a private /tmp and a read-only STATE.
//
// A fact reads the node's disks through sysfs, the udev database and the links in /dev, and it
// reads files on STATE that only root can read. It therefore runs as root, but without capabilities
// and devices.
//
// A fact that reads the fallback secret tests it on the node's encrypted volumes and needs more. It
// can read and write block devices. It keeps CAP_SYS_ADMIN, because cryptsetup maps a device if the
// kernel crypto API lacks a cipher. It has no memory limit, because cryptsetup's argon2 uses up to
// half of the node's memory.
//
// Store, when set, is the store of an image that is not running. It is mounted as the unit's
// /nix/store, and the fact's program runs from it, with links followed within it. systemd-run
// cannot set a separate argv[0]. A fact must therefore name the program itself and not a link to a
// multi-call binary, such as kmod's lsmod.
type Sandbox struct {
	Store string
}

// sandbox has the properties of every fact's unit: those of command.Hardened and some of its own.
var sandbox = append(slices.Clone(command.Hardened),
	"--property=ReadOnlyPaths=-/state",
	"--property=PrivateTmp=yes",
	"--property=PrivateNetwork=yes",
	"--property=RestrictNamespaces=yes",
	"--property=RestrictAddressFamilies=AF_UNIX AF_ALG",
	// The device nodes stay visible, because the links in /dev are needed, but the unit can only
	// open those it is given.
	"--property=DevicePolicy=closed",
)

// unprivileged has the properties for a fact that does not read the fallback secret.
var unprivileged = []string{
	"--property=CapabilityBoundingSet=",
	"--property=AmbientCapabilities=",
	"--property=MemoryMax=256M",
}

// passphraseTest has the properties for a fact that reads the fallback secret, for cryptsetup's
// passphrase test.
var passphraseTest = []string{
	"--property=CapabilityBoundingSet=CAP_SYS_ADMIN",
	"--property=AmbientCapabilities=",
	"--property=DeviceAllow=block-* rw",
	"--property=DeviceAllow=/dev/mapper/control rw",
	// cryptsetup's lock directory.
	"--property=ReadWritePaths=-/run/cryptsetup",
}

func (s Sandbox) Run(ctx context.Context, c Command, stdin []byte, limit int, stderr io.Writer) ([]byte, error) {
	unit := unitName(c.Name)
	args, err := s.command(unit, c, runTime(ctx))
	if err != nil {
		return nil, err
	}
	out, err := command.RunTo(ctx, args, stdin, limit, stderr)
	if ctx.Err() != nil {
		// systemd-run has ended, but the unit may still be running.
		command.StopUnit(unit)
	}
	return out, err
}

// runTime returns how long a unit may run before systemd stops it: until ctx's deadline, or Timeout
// without one.
func runTime(ctx context.Context) time.Duration {
	if d, ok := ctx.Deadline(); ok {
		return max(time.Until(d), time.Millisecond)
	}
	return Timeout
}

// unitName returns a unique unit name for a run of the fact.
func unitName(fact string) string {
	b := make([]byte, 6)
	rand.Read(b)
	return "chalkos-fact-" + fact + "-" + hex.EncodeToString(b) + ".service"
}

// command returns the command line that runs c as unit for at most runFor.
func (s Sandbox) command(unit string, c Command, runFor time.Duration) ([]string, error) {
	args := append([]string{"systemd-run", "--pipe", "--wait", "--quiet", "--collect", "--unit=" + unit}, sandbox...)
	if c.Secret {
		args = append(args, passphraseTest...)
	} else {
		args = append(args, unprivileged...)
	}
	// RuntimeMaxSec stops the unit even if chalkd no longer waits for it.
	args = append(args, fmt.Sprintf("--property=RuntimeMaxSec=%dms", runFor.Milliseconds()))
	argv := c.Argv
	if s.Store != "" {
		// systemd-run looks for the program on the node, so the command uses the store's path
		// there.
		args = append(args, "--property=BindReadOnlyPaths="+s.Store+":/nix/store", "--property=ExecPaths="+s.Store)
		if command.InStore(argv[0]) {
			program, err := command.ResolveInStore(s.Store, argv[0])
			if err != nil {
				return nil, err
			}
			argv = append([]string{program}, argv[1:]...)
		}
	}
	return append(append(args, "--"), argv...), nil
}
