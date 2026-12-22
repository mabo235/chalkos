// Package version has the version of chalkos and the git revision that a program was built from.
// The build sets both with the linker's -X flag. The package also has the version command that
// prints them.
package version

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
)

// Version is chalkos's version from version.nix. Revision is the git revision the program was built
// from. Both are "unknown" in a build that does not set them, such as one with go build.
var (
	Version  = "unknown"
	Revision = "unknown"
)

const long = `Prints the version of chalkos the program belongs to and the git revision it was built from.
A build from a working tree with uncommitted changes names the revision with -dirty after it, and
one that does not know its revision, such as a build outside a git checkout, names it unknown.
The command needs no secrets file or client file.`

// Command returns the version command for the program's command tree.
func Command(program string) *cobra.Command {
	return &cobra.Command{
		Use:     "version",
		Short:   "Print the version and the git revision of the build",
		Long:    long,
		Example: "  " + program + " version",
		Args:    cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "version %s\nrevision %s\n", Version, Revision)
			return err
		},
	}
}
