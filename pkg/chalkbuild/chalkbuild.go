// Package chalkbuild is the chalkbuild command, which prepares images built by Nix for the nodes of
// a chalkos cluster. It writes them as OCI image layouts, signs copies of them for Secure Boot and
// pushes layouts to registries. It also creates Bootstrap CAs, which images carry, and the client
// certificates of their installers.
package chalkbuild

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/imagesign"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/version"
)

// NewCommand returns chalkbuild's root command.
func NewCommand() *cobra.Command {
	root := cli.Root(&cobra.Command{
		Use:     "chalkbuild",
		Short:   "Prepare the images Nix builds for a chalkos cluster's nodes",
		Long:    rootLong,
		Example: rootExample,
		// A flag before a subcommand's name is parsed as a flag of the root command. The root has
		// none, so this is a usage error.
		TraverseChildren: true,
	})
	root.AddCommand(compareCommand(), ociCommand(), inspectCommand(), pushCommand(), indexCommand(), pullCommand(), copyCommand(), signCommand(), bootstrapCACommand(), version.Command("chalkbuild"))
	return root
}

// Execute runs chalkbuild's command tree with ctx, prints its error and returns the exit status. A
// usage error also prints the command's usage and returns 2. Any other error returns 1.
func Execute(ctx context.Context, root *cobra.Command) int {
	return cli.Execute(ctx, root, cli.Options{Hint: hint})
}

// hint returns advice for an image author about err, which chalkbuild prints after the error.
func hint(err error) string {
	var missing *ociimage.MissingInputError
	var read *readError
	switch {
	case errors.Is(err, ociimage.ErrNoReferrer) && errors.As(err, &read) && read.dir != "":
		return "copy the image into the directory again from a registry that holds its contract"
	case errors.Is(err, ociimage.ErrNoReferrer):
		return "push the container image's OCI layout with chalkbuild push, which pushes its contract with it"
	case errors.Is(err, imagesign.ErrNoSecureBoot):
		return "push its layout unsigned: chalkbuild sign signs images that boot under Secure Boot, such as node images"
	case errors.As(err, &missing):
		return fmt.Sprintf("pass the build's %s, the file %s of its output, with --%s", missing.Input, missing.Input, missing.Input)
	}
	return ""
}
