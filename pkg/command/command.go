// Package command runs programs from the image's store with limited output. It is used for command
// facts and for the renderers and checks of outputs. A program can print the config it reads, so
// the text of an Error has only the exit status. The program's standard error is kept separately.
package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// MaxOutput is the most bytes a program may print on standard output.
const MaxOutput = 1 << 20

// InStore reports whether path is clean and below /nix/store. A sandbox joins such a path to the
// place where the image's store is on the node, and a .. must not lead out of it.
func InStore(path string) bool {
	return strings.HasPrefix(path, "/nix/store/") && path == filepath.Clean(path)
}

// maxStderr limits how many bytes of a program's standard error are kept in an Error.
const maxStderr = 4096

// Run runs argv with stdin and returns its standard output. env is added to the caller's
// environment. More than limit bytes of output is an error. If the program fails, the error is an
// *Error with the start of its standard error. The output is returned too, because a renderer
// prints its refusals before it fails.
func Run(ctx context.Context, argv []string, stdin []byte, limit int, env ...string) ([]byte, error) {
	stderr := &capped{limit: maxStderr}
	out, err := RunTo(ctx, argv, stdin, limit, stderr, env...)
	if failed, ok := errors.AsType[*Error](err); ok {
		failed.Stderr = strings.TrimSpace(stderr.buf.String())
	}
	return out, err
}

// RunTo is like Run but streams the standard error to stderr without a limit. The Error of a failed
// program then has no Stderr.
func RunTo(ctx context.Context, argv []string, stdin []byte, limit int, stderr io.Writer, env ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	out := &limited{limit: limit}
	cmd.Stdout = out
	cmd.Stderr = stderr
	err := cmd.Run()
	if out.over {
		return nil, fmt.Errorf("it printed more than %d bytes", limit)
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		status := fmt.Sprintf("exit %d", exit.ExitCode())
		if exit.ExitCode() < 0 {
			status = exit.String()
		}
		return out.buf.Bytes(), &Error{Status: status}
	}
	if err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

// Error is the failure of a program. Its text has only the exit status, because the program may
// have printed the config it read. chalkd logs Stderr to the journal and does not return it to the
// client.
type Error struct {
	// Status is "exit N", or the signal that ended the program.
	Status string
	Stderr string
}

func (e *Error) Error() string {
	return "the command failed (" + e.Status + "); see the node's journal"
}

// capped keeps the first limit bytes of a program's standard error.
type capped struct {
	buf   bytes.Buffer
	limit int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// limited keeps up to limit bytes of a program's output and records whether there was more.
type limited struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (l *limited) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.limit {
		l.over = true
		return 0, errors.New("output limit reached")
	}
	return l.buf.Write(p)
}
