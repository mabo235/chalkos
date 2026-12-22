// Package chalkbuild is the chalkbuild command, which prepares the images Nix builds for a
// chalkos cluster's nodes: it writes them as OCI image layouts, signs copies of them for Secure
// Boot, pushes layouts to registries, and creates the Bootstrap CA images carry with its installers'
// client certificates. NewCommand returns its command tree.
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
		// A flag before a subcommand's name is parsed as the root's, which has none: a usage error.
		TraverseChildren: true,
	})
	root.AddCommand(compareCommand(), ociCommand(), inspectCommand(), pushCommand(), pullCommand(), copyCommand(), signCommand(), bootstrapCACommand(), version.Command("chalkbuild"))
	return root
}

// Execute runs chalkbuild's command tree with ctx, prints its error and returns the exit status:
// 2 and the command's usage after a usage error, 1 after another error.
func Execute(ctx context.Context, root *cobra.Command) int {
	return cli.Execute(ctx, root, cli.Options{Hint: hint})
}

// hint is what an image author can do about err, which chalkbuild prints after it.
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
