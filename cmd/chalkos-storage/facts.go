package main

import (
	"context"
	"errors"
	"io"

	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/node"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// runFacts prints a fact for the rules of the storage kinds. chalkd runs it as a command fact with
// the input on stdin, in its sandbox on the booted node. STATE is mounted read-only at /state.
func runFacts(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("facts takes the fact to print: " + node.FactDisks + " or " + node.FactFallback)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	run := tool.ExecRunner{}
	s := &node.Storage{
		Run:            run,
		Host:           storage.DefaultHost(),
		Ops:            hostops.System(run),
		StateDir:       storage.StateDir,
		BootPartitions: node.DefaultBootPartitions,
	}
	out, err := s.Facts(context.Background(), args[0], input)
	if err != nil {
		return err
	}
	_, err = stdout.Write(out)
	return err
}
