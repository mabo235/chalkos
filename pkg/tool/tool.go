// Package tool runs command-line tools such as cryptsetup, sfdisk and systemctl for chalkd, the
// installer and the storage code. Tests can replace the interface that runs them.
package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Cmd is a tool to run, with its arguments. Name is looked up in PATH.
type Cmd struct {
	Name string
	Args []string
	// Env has additional environment variables. Secrets may be passed here but never as arguments,
	// because other processes can read arguments and errors include them.
	Env []string
	// Stdin is written to the tool's standard input. A secret passed here reaches only that
	// short-lived process. Runners never log it.
	Stdin []byte
	// Quiet keeps the tool's standard error off the console, so that it is only in the error. Use
	// it for a tool that runs often and whose failure the caller reports, for example on each
	// status request.
	Quiet bool
	// WaitDelay limits how long to wait for subprocesses that inherited the output pipes.
	WaitDelay time.Duration
}

// String returns the command line, which is the name and the arguments separated by spaces.
func (c Cmd) String() string {
	return strings.Join(append([]string{c.Name}, c.Args...), " ")
}

// Runner runs a tool and returns its standard output. Tests replace it with a fake that records the
// commands.
type Runner interface {
	Exec(ctx context.Context, c Cmd) ([]byte, error)
}

// Run runs the tool called name with args on r.
func Run(ctx context.Context, r Runner, name string, args ...string) ([]byte, error) {
	return r.Exec(ctx, Cmd{Name: name, Args: args})
}

// Error is the error for a tool that exited with a non-zero status.
type Error struct {
	Command string
	Code    int
	Stderr  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s exited with status %d: %s", e.Command, e.Code, strings.TrimSpace(e.Stderr))
}

// ExecRunner runs tools from PATH. Unless the Cmd is Quiet, the tool's standard error also goes to
// the console, which shows the unit's output during boot.
type ExecRunner struct{}

func (ExecRunner) Exec(ctx context.Context, c Cmd) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.WaitDelay = c.WaitDelay
	if c.Env != nil {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	var console io.Writer = os.Stderr
	if c.Quiet {
		console = io.Discard
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(console, &stderr)
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return stdout.Bytes(), &Error{Command: c.String(), Code: ee.ExitCode(), Stderr: stderr.String()}
	}
	return stdout.Bytes(), err
}
