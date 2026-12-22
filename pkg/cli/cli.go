// Package cli has what the cobra command trees of chalkctl, chalkd, chalklab, chalkbuild and
// chalkcfg share: usage errors, root and group commands, checks of positional arguments, enum
// flags, and Execute, which prints a command's error and returns its exit status. Flavors outside
// chalkos use it too, so that their commands behave like chalkos's.
package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// ErrUsage is the error for an invalid command line. Execute then also prints the command's usage
// and exits with 2.
var ErrUsage = errors.New("usage")

// Usagef returns a usage error with the formatted message.
func Usagef(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrUsage}, args...)...)
}

// usage wraps a non-nil err in ErrUsage.
func usage(err error) error {
	if err == nil || errors.Is(err, ErrUsage) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUsage, err)
}

// Status is the error of a command that has already said why it failed. Execute prints nothing more
// and exits with the status. A diagnostic can use it to pass on another tool's status.
type Status int

func (s Status) Error() string { return "exit status " + strconv.Itoa(int(s)) }

// Exit is the error of a command with an exit status of its own, such as chalkctl's 75 when another
// run took over its cluster. Execute prints Err like any error, with joined errors on separate
// lines. It exits with Status, or with 130 if the command was interrupted.
type Exit struct {
	Status int
	Err    error
}

func (e *Exit) Error() string { return e.Err.Error() }
func (e *Exit) Unwrap() error { return e.Err }

// Root makes root the root Group of a command tree that Execute runs. Every flag error becomes a
// usage error. cobra prints nothing, because Execute prints errors and the usage.
func Root(root *cobra.Command) *cobra.Command {
	root.SilenceErrors = true
	root.SilenceUsage = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usage(err) })
	return Group(root)
}

// Group makes cmd a command that only has subcommands. Running it without a subcommand, or with an
// unknown one, is a usage error.
func Group(cmd *cobra.Command) *cobra.Command {
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
			if cmd.SuggestionsMinimumDistance <= 0 {
				cmd.SuggestionsMinimumDistance = 2 // cobra's default
			}
			if s := cmd.SuggestionsFor(args[0]); len(s) > 0 && !cmd.DisableSuggestions {
				msg += "\n\nDid you mean this?\n\t" + strings.Join(s, "\n\t")
			}
			return Usagef("%s", msg)
		}
		return nil
	}
	cmd.RunE = func(*cobra.Command, []string) error { return ErrUsage }
	return cmd
}

// NoArgs refuses positional arguments with a usage error.
func NoArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 && !cmd.HasSubCommands() {
		return Usagef("%s takes no arguments", cmd.CommandPath())
	}
	return usage(cobra.NoArgs(cmd, args))
}

// ExactArgs returns a usage error unless there are exactly n positional arguments.
func ExactArgs(n int) cobra.PositionalArgs {
	return wrap(cobra.ExactArgs(n))
}

// RangeArgs returns a usage error unless there are min to max positional arguments.
func RangeArgs(min, max int) cobra.PositionalArgs {
	return wrap(cobra.RangeArgs(min, max))
}

// MinimumNArgs returns a usage error for fewer than n positional arguments.
func MinimumNArgs(n int) cobra.PositionalArgs {
	return wrap(cobra.MinimumNArgs(n))
}

func wrap(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error { return usage(check(cmd, args)) }
}

// Options change how Execute ends.
type Options struct {
	// Interruptible makes a command whose context has ended exit with 130, as after SIGINT,
	// whatever its error.
	Interruptible bool
	// SplitJoined prints joined errors on separate lines, each after the root's name, like log
	// lines. It does not apply to usage errors.
	SplitJoined bool
	// Hint, when set, returns advice for the user about an error. Execute prints it on a line after
	// the error, unless it is empty or the error is a usage error. Library errors say what went
	// wrong, and only the tool knows which of its commands can fix it.
	Hint func(error) string
}

// Execute runs the command tree of root with ctx, prints its error and returns the exit status:
//
//   - 0 after success;
//   - the status of a Status, without printing anything;
//   - 130 after any other error once ctx has ended, if opts.Interruptible is set;
//   - 2 after a usage error, for which it also prints the command's usage;
//   - the status of an Exit;
//   - 1 after any other error.
func Execute(ctx context.Context, root *cobra.Command, opts Options) int {
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return 0
	}
	if s, ok := errors.AsType[Status](err); ok {
		return int(s)
	}
	if isUsage(cmd, err) {
		err = usage(err)
	}
	status := 1
	exit, isExit := errors.AsType[*Exit](err)
	switch {
	// A command ended by Ctrl-C exits as after SIGINT, even if its error does not say so. For
	// example, age's error for an SSH key's passphrase does not.
	case opts.Interruptible && ctx.Err() != nil:
		status = 130
	case errors.Is(err, ErrUsage):
		status = 2
	case isExit:
		status = exit.Status
	}
	if err != ErrUsage {
		printed, split := err, opts.SplitJoined && status != 2
		if isExit {
			printed, split = exit.Err, true
		}
		for _, e := range lines(printed, split) {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", root.Name(), e)
		}
		if opts.Hint != nil && status != 2 {
			if hint := opts.Hint(err); hint != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", root.Name(), hint)
			}
		}
	}
	if status == 2 {
		fmt.Fprint(cmd.ErrOrStderr(), cmd.UsageString())
	}
	return status
}

// isUsage reports whether cobra failed cmd before running it, with an error that bypasses the flag
// error function: a missing required flag, a wrong combination of flags, or arguments that a leaf's
// Args refuses. Every error of a command with subcommands counts, because a flag before a
// subcommand's name is parsed as its own.
func isUsage(cmd *cobra.Command, err error) bool {
	if errors.Is(err, ErrUsage) {
		return false
	}
	return cmd.HasSubCommands() || cmd.ValidateRequiredFlags() != nil || cmd.ValidateFlagGroups() != nil ||
		cmd.ValidateArgs(cmd.Flags().Args()) != nil
}

// lines returns the errors joined in err if split is set, otherwise only err.
func lines(err error, split bool) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok && split {
		return j.Unwrap()
	}
	return []error{err}
}

// Enum returns a flag value that accepts only the values in allowed. typ is the name of its type in
// the usage text.
func Enum[T ~string](p *T, typ string, allowed ...T) pflag.Value {
	return &enum[T]{p, typ, allowed}
}

type enum[T ~string] struct {
	p       *T
	typ     string
	allowed []T
}

func (e *enum[T]) String() string { return string(*e.p) }
func (e *enum[T]) Type() string   { return e.typ }

func (e *enum[T]) Set(v string) error {
	if !slices.Contains(e.allowed, T(v)) {
		names := make([]string, len(e.allowed))
		for i, a := range e.allowed {
			names[i] = string(a)
		}
		return errors.New("want " + strs.Or(names))
	}
	*e.p = T(v)
	return nil
}

// DetailsAnnotation is the annotation with the rest of a command's description. The generated
// reference page shows it after Long. --help leaves it out, so that the usage and examples fit on
// one screen.
const DetailsAnnotation = "chalkos.dev/details"

// Details sets the DetailsAnnotation of cmd and returns cmd.
func Details(cmd *cobra.Command, details string) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[DetailsAnnotation] = details
	return cmd
}
