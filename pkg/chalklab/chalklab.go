// Package chalklab is the chalklab command. It runs the nodes of a chalkos cluster as QEMU virtual
// machines on this machine, each with Secure Boot and a TPM. A supervisor in the background keeps
// such a lab running.
package chalklab

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/lab"
)

// app is the environment shared by all of chalklab's commands. It uses the streams of the command
// that runs, so tests and programs that embed chalklab can capture the output.
type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	// output runs a program and returns its standard output. The program's standard error goes to
	// stderr.
	output func(ctx context.Context, name string, args ...string) ([]byte, error)
	// chalkctl runs chalkctl and writes its output to out. If out is not stdout, because chalklab
	// reads the output, its errors go to out too. chalkctl asks for secrets on the terminal itself.
	chalkctl func(ctx context.Context, out io.Writer, args ...string) error
	// maintenance waits until a node of the lab is in maintenance mode and its chalkd answers. It
	// returns the fingerprint of chalkd's certificate.
	maintenance func(ctx context.Context, l *lab.Lab, n lab.Node) (string, error)
	// supervise is the hidden command that runs a lab's supervisor.
	supervise *cobra.Command
}

// NewCommand returns chalklab's root command. It finds chalkctl and the other programs on PATH.
func NewCommand() *cobra.Command {
	a := &app{maintenance: maintenance}
	a.output = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stderr = a.stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		}
		return out, nil
	}
	a.chalkctl = func(ctx context.Context, out io.Writer, args ...string) error {
		cmd := exec.CommandContext(ctx, "chalkctl", args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, out, out
		if out == a.stdout {
			cmd.Stderr = a.stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("chalkctl %s: %w", args[0], err)
		}
		return nil
	}
	return newCommand(a)
}

// with sets the environment's streams to those of cmd. It changes the environment in place, because
// the functions that run programs read the streams from it.
func (a *app) with(cmd *cobra.Command) *app {
	a.stdin, a.stdout, a.stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	return a
}

func newCommand(a *app) *cobra.Command {
	root := cli.Root(&cobra.Command{
		Use:     "chalklab",
		Short:   "Run a chalkos cluster's nodes as QEMU virtual machines on this machine",
		Long:    rootLong,
		Example: rootExample,
		// A flag before a subcommand's name is parsed as a flag of the root command. The root has
		// none, so this is a usage error.
		TraverseChildren: true,
	})
	a.supervise = &cobra.Command{
		Use:    "supervise <dir>",
		Short:  "Run a lab's VMs in the background",
		Hidden: true,
		Args:   cli.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// create starts the supervisor in the background, where it must survive the terminal
			// closing.
			signal.Ignore(syscall.SIGHUP)
			if err := lab.DenyIOURing(); err != nil {
				return err
			}
			return lab.Supervise(cmd.Context(), args[0], cmd.ErrOrStderr())
		},
	}
	root.AddCommand(
		a.createCommand(),
		a.statusCommand(),
		a.startCommand(),
		a.consoleCommand(),
		a.signCommand(),
		a.destroyCommand(),
		a.supervise,
	)
	return root
}

// command makes cmd call run with the environment, set to the streams of the command that runs.
func (a *app) command(cmd *cobra.Command, run func(a *app, ctx context.Context, args []string) error) *cobra.Command {
	cmd.RunE = func(c *cobra.Command, args []string) error {
		return run(a.with(c), c.Context(), args)
	}
	return cmd
}

// Execute runs chalklab's command tree with ctx, prints its error and returns the exit status. A
// usage error also prints the command's usage and returns 2. Any other error returns 1.
func Execute(ctx context.Context, root *cobra.Command) int {
	return cli.Execute(ctx, root, cli.Options{})
}

// superviseArgs returns the arguments that run the hidden supervise command. They are also correct
// when chalklab's command tree is below another root.
func (a *app) superviseArgs(dir string) []string {
	return append(strings.Fields(a.supervise.CommandPath())[1:], dir)
}
