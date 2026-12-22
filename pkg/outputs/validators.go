package outputs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
)

// Validator is a validator declared in validators.json.
type Validator struct {
	// Inputs are the names of the kinds whose documents the program reads.
	Inputs []string `json:"inputs"`
	// Program is a program of the image's store with its arguments. chalkd appends "validate" and
	// the validator's name.
	Program []string `json:"program"`
}

// ReadValidators reads the validators an image declares. A missing file means no validators.
func ReadValidators(path string) (map[string]Validator, error) {
	return jsonfile.ReadDefs(path, string(RoleValidator), func(name string, v Validator) error { return v.check(name) })
}

// check refuses a validator that chalkd could not run: one that checkDefinition refuses, or one
// without input kinds.
func (v Validator) check(name string) error {
	if err := checkDefinition(name, v.Inputs, map[string][]string{partProgram: v.Program}); err != nil {
		return err
	}
	if len(v.Inputs) == 0 {
		return errors.New("it reads no kind")
	}
	return nil
}

// Validate runs every validator of defs on in, sorted by name, below Root/.validating. It returns
// the failures of those that refused the config or did not finish. Each validator gets an empty,
// read-only $OUT and cannot open netlink sockets. An error means a problem of chalkd itself.
func (r Renderer) Validate(ctx context.Context, defs map[string]Validator, in Input) ([]Failure, error) {
	if len(defs) == 0 {
		return nil, nil
	}
	dir := filepath.Join(r.Root, ".validating")
	// Remove what an interrupted run left behind.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	var failures []Failure
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		v := defs[name]
		out, err := scratch(dir, name)
		if err != nil {
			return nil, fmt.Errorf("validator %s: %w", name, err)
		}
		stdin, err := in.stdin(v.Inputs)
		if err != nil {
			return nil, fmt.Errorf("validator %s: %w", name, err)
		}
		argv := append(slices.Clip(v.Program), "validate", name)
		err = r.run(ctx, in.Node, RoleValidator, name, partProgram, Program{Argv: argv, Stdin: stdin, Out: out, Report: true})
		os.RemoveAll(out)
		if err != nil {
			failures = append(failures, failure(RoleValidator, name, err))
		}
	}
	return failures, nil
}

// A ValidateFunc is a validator that is linked into a program. It gets the same input that a
// validator's program reads on standard input, and returns its refusals. An error means that the
// validator itself failed.
type ValidateFunc func(stdin []byte) ([]refusals.Refusal, error)

// LinkedValidator is a validator that is linked into a program. Name is the name under which an
// image declares it. Inputs are the kinds whose documents it reads.
type LinkedValidator struct {
	Name     string
	Inputs   []string
	Validate ValidateFunc
}

// RunLinked runs the linked validators in-process on in, in the given order. It returns the
// failures of those that refused the config or failed.
func RunLinked(linked []LinkedValidator, in Input) []Failure {
	var failures []Failure
	for _, l := range linked {
		if err := runLinked(l, in); err != nil {
			failures = append(failures, failure(RoleValidator, l.Name, err))
		}
	}
	return failures
}

// runLinked runs l on in and parses its refusals like a program's report, so the same limits apply
// to both. Unprintable runes first become spaces, as in chalkos-render, so that a message quoting
// one is still a valid refusal.
func runLinked(l LinkedValidator, in Input) error {
	stdin, err := in.stdin(l.Inputs)
	if err != nil {
		return err
	}
	rs, err := l.Validate(stdin)
	if err != nil {
		return fmt.Errorf("its %s failed: %w", partProgram, err)
	}
	for i := range rs {
		rs[i].Message = refusals.Printable(rs[i].Message)
	}
	report, err := refusals.Encode(rs)
	if err != nil {
		return err
	}
	if rs, err = refusals.Parse(report); err != nil {
		return fmt.Errorf("its %s's report: %w", partProgram, err)
	}
	if len(rs) > 0 {
		return &refused{partProgram, rs}
	}
	return nil
}
