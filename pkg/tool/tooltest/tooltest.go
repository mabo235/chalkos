// Package tooltest provides a fake tool.Runner for tests.
package tooltest

import (
	"context"
	"strings"
	"sync"

	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Rule is the answer to commands whose line starts with Prefix. The line is the name and the
// arguments separated by spaces. If Times is greater than 0, the rule answers only that many
// commands.
type Rule struct {
	Prefix string
	Out    string
	Err    error
	Times  int
}

// Runner records the commands it runs and answers each with the first rule that matches. A command
// without a matching rule succeeds without output. Runner is safe for concurrent use, but tests may
// read its fields only after the code under test has returned.
type Runner struct {
	mu    sync.Mutex
	Rules []Rule
	// Calls are the command lines that were run, in order.
	Calls []string
	// Cmds are the commands that were run, in order, with their environment, input and Quiet.
	Cmds []tool.Cmd
	// Before, if set, is called with each command line before the command is answered.
	Before func(line string)
	// Ended are the command lines that were run after their context had ended, in order.
	Ended []string
}

func (f *Runner) Exec(ctx context.Context, c tool.Cmd) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := c.String()
	f.Calls = append(f.Calls, l)
	if ctx.Err() != nil {
		f.Ended = append(f.Ended, l)
	}
	f.Cmds = append(f.Cmds, c)
	if f.Before != nil {
		f.Before(l)
	}
	for i := range f.Rules {
		r := &f.Rules[i]
		if r.Times < 0 || !strings.HasPrefix(l, r.Prefix) {
			continue
		}
		if r.Times > 0 {
			r.Times--
			if r.Times == 0 {
				r.Times = -1
			}
		}
		return []byte(r.Out), r.Err
	}
	return nil, nil
}

// Cmd returns the last command run with this command line, and whether there was one.
func (f *Runner) Cmd(line string) (tool.Cmd, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.Cmds) - 1; i >= 0; i-- {
		if f.Cmds[i].String() == line {
			return f.Cmds[i], true
		}
	}
	return tool.Cmd{}, false
}

// ResetCalls clears the recorded commands. The code under test may still be running commands.
func (f *Runner) ResetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = nil
	f.Cmds = nil
	f.Ended = nil
}
