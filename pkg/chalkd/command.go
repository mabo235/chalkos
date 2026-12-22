package chalkd

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
)

// NewCommand returns chalkd's root command with the subcommands cmds. A flavor's commands are in
// the flavor's own binary, which its units run.
func NewCommand(cmds ...*cobra.Command) *cobra.Command {
	root := cli.Root(&cobra.Command{
		Use:   "chalkd",
		Short: "The chalkos node agent",
		Long:  "chalkd is the chalkos node agent. It serves the node API on port 50000 and applies the node's\nconfig at boot.",
	})
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(cmds...)
	return root
}

// Execute runs the command tree root and prints its error, with joined errors one per line. It
// returns exit status 0 on success, 2 after a usage error, for which it also prints the usage, and
// 1 after any other error.
func Execute(root *cobra.Command) int {
	return cli.Execute(context.Background(), root, cli.Options{SplitJoined: true})
}
