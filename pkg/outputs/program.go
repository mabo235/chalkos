package outputs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Input is what renderers and validators read: the node's name and its redacted config set with
// defaults. Schemas identify the secretRef fields. A hash replaces each hidden value, so the states
// still change when a secret changes.
type Input struct {
	Node      string
	Documents config.Redacted
	Schemas   *schema.Schemas
}

// stdin returns the standard input of a program that reads the kinds. It has the node's name and
// the documents of each kind as rules see them, sorted by name and with their schema defaults. A
// kind without documents gets an empty list. No program sees the values of a Secret.
func (in Input) stdin(kinds []string) ([]byte, error) {
	docs := map[string][]any{}
	for _, kind := range kinds {
		docs[kind] = []any{}
	}
	for _, doc := range in.of(kinds) {
		docs[doc.Kind] = append(docs[doc.Kind], doc.Object)
	}
	return json.Marshal(map[string]any{
		"node":      map[string]any{"name": in.Node},
		"documents": docs,
	})
}

// of returns the documents of the kinds without the Secrets, sorted by kind and name.
func (in Input) of(kinds []string) []config.Document {
	var out []config.Document
	for _, doc := range in.Documents.Documents() {
		if !doc.IsSecret() && slices.Contains(kinds, doc.Kind) {
			out = append(out, doc)
		}
	}
	slices.SortStableFunc(out, func(a, b config.Document) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// Role says whether a definition of the image is an output or a validator.
type Role string

const (
	RoleOutput    Role = "output"
	RoleValidator Role = "validator"
)

// A Failure is an output or validator that refused the config or did not finish. Standard error
// goes only to the journal, because it may contain the documents the program read.
type Failure struct {
	Name     string
	Role     Role
	Problem  string
	Refusals []refusals.Refusal
}

func (f Failure) Error() string { return string(f.Role) + " " + f.Name + ": " + f.Problem }

// OffNode returns the text of Error without the pointer to the journal. It is for callers that run
// the programs elsewhere and log standard error themselves, such as an image's build.
func (f Failure) OffNode() string {
	s := f.Error()
	if i := strings.LastIndex(s, logsHint); i >= 0 {
		return s[:i]
	}
	return strings.TrimSuffix(s, journalHint)
}

// The endings of the message about a failed program, which tell where its standard error is.
// logsHint starts the command that shows the journal of a sandbox unit. journalHint is for programs
// that ran outside a unit.
const (
	logsHint    = "; see chalkctl logs "
	journalHint = "; see the node's journal"
)

// seeJournal returns the ending of the message about a program that failed on the node. unit is
// empty if the program did not run in a unit of its own.
func seeJournal(node, unit string) string {
	if unit == "" {
		return journalHint
	}
	return logsHint + cmp.Or(node, "<node>") + " --unit=" + unit
}

// Message returns the message for a config that the failures refuse, joined by "; ". The refusals
// come first. Each appears once, because programs that share a check can report the same one. The
// other failures follow.
func Message(failures []Failure) string {
	var refused []refusals.Refusal
	var msgs []string
	for _, f := range failures {
		if len(f.Refusals) == 0 {
			msgs = append(msgs, f.Error())
		}
		refused = append(refused, f.Refusals...)
	}
	if len(refused) > 0 {
		msgs = append([]string{refusals.Message(refused)}, msgs...)
	}
	return strings.Join(msgs, "; ")
}

// Join returns the failures as one error, in the given order.
func Join(failures []Failure) error {
	errs := make([]error, len(failures))
	for i, f := range failures {
		errs[i] = f
	}
	return errors.Join(errs...)
}

// failure returns the Failure of the output or validator name for err. If err is a *refused, it
// includes the refusals.
func failure(role Role, name string, err error) Failure {
	f := Failure{Name: name, Role: role, Problem: err.Error()}
	if r, ok := errors.AsType[*refused](err); ok {
		f.Refusals = r.refusals
	}
	return f
}

// refused is the error of a program that refused the config, with the refusals it reported. part
// says which program it was.
type refused struct {
	part     string
	refusals []refusals.Refusal
}

func (r *refused) Error() string {
	lines := make([]string, len(r.refusals))
	for i, x := range r.refusals {
		lines[i] = x.String()
	}
	return "its " + r.part + " refused the config: " + strings.Join(lines, "; ")
}

// The names of a definition's programs in failures.
const (
	partRenderer = "renderer"
	partCheck    = "check"
	partProgram  = "program"
)

// run runs p, which is the given part of the output or validator name, with the runner and timeout
// of r. node is the node's name.
//
// Refusals that a renderer or validator prints on standard output become a *refused, whatever the
// exit status. If it exits 0 and prints anything else, it fails. The standard output of a check is
// discarded, because a service's own check may print the files.
//
// If the program fails, its standard error is logged, or the unit whose journal has it.
func (r Renderer) run(ctx context.Context, node string, role Role, name, part string, p Program) error {
	p.Timeout = cmp.Or(r.Timeout, DefaultTimeout)
	printed, err := r.Run.Run(ctx, p)
	failed, _ := errors.AsType[*ProgramError](err)
	if failed != nil {
		if failed.Unit != "" {
			log.Printf("%s %s: its %s %s failed (%s); what it wrote to standard error is in the journal of %s", role, name, part, p.Argv[0], failed.Status, failed.Unit)
		} else {
			log.Printf("%s %s: its %s %s failed (%s): %q", role, name, part, p.Argv[0], failed.Status, failed.Stderr)
		}
	}
	if p.Report && (err == nil || failed != nil) {
		rs, perr := refusals.Parse(printed)
		switch {
		case perr != nil && failed != nil:
			// The program's own failure is more useful than the error about its output.
			log.Printf("%s %s: its %s %s printed no report of refusals: %v", role, name, part, p.Argv[0], perr)
		case perr != nil:
			return fmt.Errorf("its %s's standard output: %w", part, perr)
		case len(rs) > 0:
			return &refused{part, rs}
		}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("its %s did not finish within %s", part, p.Timeout)
	case failed != nil && part == partCheck:
		return fmt.Errorf("its check refused the rendered files (%s)%s", failed.Status, seeJournal(node, failed.Unit))
	case failed != nil:
		return fmt.Errorf("its %s failed (%s)%s", part, failed.Status, seeJournal(node, failed.Unit))
	}
	return fmt.Errorf("its %s: %w", part, err)
}

// scratch creates a new directory below parent for a program of the definition name. It also
// creates parent if needed. The renderers' user can read the directory.
func scratch(parent, name string) (string, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, name+".")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// plainName matches the name of an output or a validator. The name appears in refusals, directory
// names and a validator's arguments.
var plainName = constants.PlainName

// checkDefinition refuses a definition that chalkd could not run: a name that is not plain, the
// input Secret, or a program without an absolute path. The image's build checks what needs the
// store: that the programs are in it and the kinds are declared.
func checkDefinition(n string, inputs []string, programs map[string][]string) error {
	if !plainName.MatchString(n) {
		return errors.New("the name is not lower-case letters, digits and dashes")
	}
	if slices.Contains(inputs, "Secret") {
		return errors.New("it reads Secret documents, whose values no program reads")
	}
	for _, part := range slices.Sorted(maps.Keys(programs)) {
		if argv := programs[part]; len(argv) == 0 || !filepath.IsAbs(argv[0]) {
			return fmt.Errorf("the %s %q names no program by its absolute path", part, strings.Join(argv, " "))
		}
	}
	return nil
}
