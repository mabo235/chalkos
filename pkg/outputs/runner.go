package outputs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
)

// A Program is a renderer, a check or a validator to run.
//
// Out is its $OUT. A renderer may write there, a check may only read it, and a validator gets an
// empty directory. The sandbox keeps the program's input and output in files beside Out. It names
// the unit after Out's base name, which is the definition's name and a unique suffix.
//
// Report keeps standard output, up to refusals.MaxReport bytes, as a report of refusals. Otherwise
// it is discarded. Netlink allows netlink sockets, which checks such as nft --check need. Timeout
// limits the run time.
type Program struct {
	Argv    []string
	Stdin   []byte
	Out     string
	Write   bool
	Report  bool
	Netlink bool
	Timeout time.Duration
}

// Runner runs renderers, checks and validators. If a program reports refusals, Run returns what it
// printed, even if the program failed. The error is a ProgramError if the program failed. If it did
// not finish within its timeout, the error wraps context.DeadlineExceeded.
type Runner interface {
	Run(ctx context.Context, p Program) ([]byte, error)
}

// A ProgramError is the failure of a renderer, a check or a validator. Status is "exit N" or the
// reason why systemd stopped it. Stderr is the start of its standard error. In the sandbox Stderr
// is empty, and Unit is the transient unit whose journal has it.
type ProgramError struct {
	Status, Stderr, Unit string
}

func (e *ProgramError) Error() string { return "the program failed (" + e.Status + ")" }

// RenderUser is the unprivileged system user that runs renderers, checks and validators on a node.
// It owns $OUT while the renderer writes there.
const RenderUser = "chalkos-render"

// Sandbox runs programs as oneshot transient units with the properties of command.Hardened. They
// run as RenderUser, without capabilities, devices or network. STATE and /var are hidden, so a
// program cannot read the value of a Secret. Standard error goes to the journal, and a report goes
// to a file of chalkd's.
//
// A renderer can write only to $OUT. Only a check can open netlink sockets in addition to Unix
// ones. They reach only the check's own network namespace. Even so, nf_tables there loads the
// kernel modules a ruleset uses, despite ProtectKernelModules.
//
// Renders at boot run before the system bus is up, so systemd-run uses the manager's private
// socket. It cannot follow a unit over that socket, which rules out --wait and --pipe. Instead,
// stdin comes from a file. The start job of a oneshot ends with the program, and the unit has the
// program's exit status. The units have no default dependencies, because those would wait for
// sysinit.target.
type Sandbox struct{}

// stopMargin is how much longer than a program's timeout chalkd waits for systemd-run. The unit's
// own timeout then stops the program first, and the unit's result says so.
const stopMargin = 10 * time.Second

// DefaultTimeout limits a program if the Renderer has no timeout. A delivery holds the config lock
// while it renders outputs and runs validators.
const DefaultTimeout = 30 * time.Second

// sandbox has the properties of Sandbox's units: those of command.Hardened and the ones below.
var sandbox = append(slices.Clone(command.Hardened),
	"--property=User="+RenderUser,
	"--property=CapabilityBoundingSet=",
	"--property=AmbientCapabilities=",
	// A private /tmp. The size limit keeps a renderer from filling the memory.
	"--property=TemporaryFileSystem=/tmp:size=16M,mode=1777",
	// No file the program writes can grow past MaxSize. This includes standard output, so a
	// renderer that prints endlessly is stopped before it fills the outputs' tmpfs.
	fmt.Sprintf("--property=LimitFSIZE=%d", MaxSize),
	"--property=PrivateDevices=yes",
	"--property=PrivateNetwork=yes",
	// nft --check runs in unshare --map-root-user --net.
	"--property=RestrictNamespaces=user net",
	"--property=InaccessiblePaths=-/state -/var",
	// A program that uses too much memory must not starve the node during a boot or while chalkd
	// holds the config lock. The largest programs, the checks of vtysh and Kea, use up to about 24
	// MiB.
	"--property=MemoryMax=256M",
	"--property=DefaultDependencies=no",
)

// sandboxArgs returns the systemd-run command line that runs p as unit. The program reads input. If
// it reports refusals, its standard output goes to output.
func sandboxArgs(unit string, p Program, input, output string) []string {
	// Without --expand-environment=no, the manager would expand $NAME and ${NAME} in the program's
	// arguments. The checks of chalkos-render contain $OUT and $FILE, which must stay literal, as
	// with Direct.
	args := append([]string{"systemd-run", "--quiet", "--expand-environment=no", "--service-type=oneshot", "--unit=" + unit}, sandbox...)
	stdout := "null"
	if p.Report {
		// Only root can access the file. The manager opens it before the unit drops its privileges.
		stdout = "truncate:" + output
	}
	args = append(args,
		// A oneshot unit is starting until its program exits.
		fmt.Sprintf("--property=TimeoutStartSec=%dms", p.Timeout.Milliseconds()),
		"--setenv=OUT="+p.Out,
		"--property=StandardInput=file:"+input,
		"--property=StandardOutput="+stdout,
		"--property=StandardError=journal",
	)
	// $OUT is below /run/chalkos, which command.Hardened hides. The unit binds it back, writable
	// only for a renderer.
	if p.Write {
		args = append(args, "--property=BindPaths="+p.Out)
	} else {
		args = append(args, "--property=BindReadOnlyPaths="+p.Out)
	}
	families := "AF_UNIX"
	if p.Netlink {
		// Netlink reaches only the program's own network namespace, from PrivateNetwork or its own
		// unshare. nft --check needs it to pass a ruleset to the kernel.
		families += " AF_NETLINK"
	}
	args = append(args, "--property=RestrictAddressFamilies="+families)
	return append(append(args, "--"), p.Argv...)
}

func (Sandbox) Run(ctx context.Context, p Program) ([]byte, error) {
	input, output := p.Out+".input", p.Out+".output"
	if err := os.WriteFile(input, p.Stdin, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(input)
	if p.Report {
		// systemd truncates the file but keeps its mode, so only root can read it.
		if err := os.WriteFile(output, nil, 0o600); err != nil {
			return nil, err
		}
		defer os.Remove(output)
	}
	if p.Write {
		u, err := user.Lookup(RenderUser)
		if err != nil {
			return nil, fmt.Errorf("the renderers' user: %w", err)
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		if err := os.Chown(p.Out, uid, gid); err != nil {
			return nil, err
		}
	}
	unit := unitOf(p.Out)
	waitCtx, cancel := context.WithTimeout(ctx, p.Timeout+stopMargin)
	defer cancel()
	_, err := command.Run(waitCtx, sandboxArgs(unit, p, input, output), nil, command.MaxOutput, command.Manager)
	if waitCtx.Err() != nil {
		// systemd-run has ended, but the unit may still be running.
		command.StopUnit(unit)
		return nil, fmt.Errorf("%s: %w", unit, waitCtx.Err())
	}
	var printed []byte
	if p.Report {
		var rerr error
		if printed, rerr = readOutput(output); rerr != nil {
			return nil, rerr
		}
	}
	exit, ok := errors.AsType[*command.Error](err)
	if !ok {
		return printed, err
	}
	// A failed unit stays loaded with its result until it is reset.
	result, status, ok := command.FailedUnit(unit)
	switch {
	case !ok:
		return printed, &ProgramError{Status: exit.Status, Unit: unit}
	case result == "timeout":
		return nil, fmt.Errorf("%s: %w", unit, context.DeadlineExceeded)
	}
	return printed, &ProgramError{Status: status, Unit: unit}
}

// unitOf returns the name of the transient unit for a program. out is the program's $OUT, a
// directory made by scratch. The unit is named after the definition and the directory's unique
// suffix, such as chalkos-render-bird-conf-1234.service. A long definition name is cut so that the
// unit name fits in the 255 bytes systemd allows.
func unitOf(out string) string {
	const prefix = "chalkos-render-"
	name, suffix, _ := strings.Cut(filepath.Base(out), ".")
	tail := "-" + suffix + ".service"
	return prefix + name[:min(len(name), 255-len(prefix)-len(tail))] + tail
}

// readOutput reads what a program printed into the file at path. It fails if that is more than
// refusals.MaxReport bytes, as Direct does.
func readOutput(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, refusals.MaxReport+1))
	if err != nil {
		return nil, err
	}
	if len(data) > refusals.MaxReport {
		return nil, fmt.Errorf("it printed more than %d bytes", refusals.MaxReport)
	}
	return data, nil
}

// Direct runs programs without a sandbox. The image's build, its checker and tests use it. While a
// program without Write runs, Direct removes the write permission from $OUT and everything below
// it, so $OUT is read-only as in the sandbox. This does not stop root, or a program that restores
// the permission itself.
type Direct struct{}

func (Direct) Run(ctx context.Context, p Program) (printed []byte, err error) {
	if !p.Write {
		restore, roErr := readOnly(p.Out)
		if roErr != nil {
			return nil, roErr
		}
		defer func() { err = errors.Join(err, restore()) }()
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	limit := command.MaxOutput
	if p.Report {
		limit = refusals.MaxReport
	}
	printed, err = command.Run(ctx, p.Argv, p.Stdin, limit, "OUT="+p.Out)
	if !p.Report {
		printed = nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if failed, ok := errors.AsType[*command.Error](err); ok {
		return printed, &ProgramError{Status: failed.Status, Stderr: failed.Stderr}
	}
	return printed, err
}

// readOnly removes the write permission from dir and everything below it. It returns a function
// that restores the modes.
func readOnly(dir string) (func() error, error) {
	modes := map[string]fs.FileMode{}
	restore := func() error {
		var errs []error
		for path, mode := range modes {
			errs = append(errs, os.Chmod(path, mode))
		}
		return errors.Join(errs...)
	}
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		if err := os.Chmod(path, mode&^0o222); err != nil {
			return err
		}
		modes[path] = mode
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, restore())
	}
	return restore, nil
}
