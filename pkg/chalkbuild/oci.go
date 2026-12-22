package chalkbuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

func ociCommand() *cobra.Command {
	var stream string
	var declared []string
	cmd := &cobra.Command{
		Use:     "oci <image dir> <layout dir>",
		Short:   "Write an image directory as an OCI image layout",
		Long:    ociLong,
		Example: ociExample,
		Args:    cli.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b := ociimage.Build{Dir: args[0], ContractFiles: make(map[string]string)}
			for _, arg := range declared {
				name, path, ok := strings.Cut(arg, "=")
				if !ok || name == "" || path == "" {
					return cli.Usagef("--contract-file expects name=path")
				}
				if _, dup := b.ContractFiles[name]; dup {
					return cli.Usagef("--contract-file names %q twice", name)
				}
				b.ContractFiles[name] = path
			}
			if stream != "" {
				b.Inputs = map[ociimage.BuildInput]string{ociimage.StreamInput: stream}
			}
			return writeOCI(cmd.Context(), cmd.OutOrStdout(), b, args[1])
		},
	}
	cmd.Flags().StringArrayVar(&declared, "contract-file", nil, "check a declared name=path against the decoded OCI contract before publishing the layout (repeat for each file)")
	cmd.Flags().StringVar(&stream, string(ociimage.StreamInput), "", "the program that writes a container image's runnable image as a docker archive: its build's stream")
	return cmd
}

// writeOCI writes the OCI image layout of the build b to out and prints the digests of its root
// manifest and of each referrer. The platform in the build's metadata.json decides the format.
func writeOCI(ctx context.Context, stdout io.Writer, b ociimage.Build, out string) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	descs, err := ociimage.WriteBuildLayout(ctx, b, out)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote %s, manifest %s", out, descs[0].Digest)
	for _, d := range descs[1:] {
		fmt.Fprintf(stdout, ", referrer %s", d.Digest)
	}
	fmt.Fprintln(stdout)
	return nil
}

func pushCommand() *cobra.Command {
	var reg Registry
	cmd := &cobra.Command{
		Use:     "push <layout dir> <reference>",
		Short:   "Push an OCI image layout to a registry",
		Long:    pushLong,
		Example: pushExample,
		Args:    cli.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return push(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), reg, args[0], args[1])
		},
	}
	reg.AddFlags(cmd.Flags())
	return cmd
}

// push pushes every manifest of the image in the layout dir to ref. It prints the root manifest's
// reference by digest to stdout, and each attached referrer to stderr.
func push(ctx context.Context, stdout, stderr io.Writer, reg Registry, dir, ref string) error {
	ms, err := ociimage.ReadLayout(ctx, dir)
	if err != nil {
		return err
	}
	pinned, err := reg.Push(ctx, ms, ref)
	if err != nil {
		return err
	}
	for _, img := range ms.Referrers {
		d, err := img.Digest()
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "attached %s (%s on %s, root hash %.12s)\n", d, ms.Metadata.Name, ms.Header.Platform, ms.Header.RootHash)
	}
	fmt.Fprintln(stdout, pinned)
	return nil
}

func indexCommand() *cobra.Command {
	var reg Registry
	cmd := &cobra.Command{
		Use:     "index <reference> <image reference>...",
		Short:   "Offer pushed images of several architectures under one tag",
		Long:    indexLong,
		Example: indexExample,
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := reg.Source(args[0])
			if err != nil {
				return err
			}
			pinned, err := ociimage.PushIndex(cmd.Context(), args[0], args[1:], src)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), pinned)
			return nil
		},
	}
	reg.AddFlags(cmd.Flags())
	return cmd
}

func pullCommand() *cobra.Command {
	var reg Registry
	var layout bool
	var architecture string
	cmd := &cobra.Command{
		Use:     "pull <reference> <dir>",
		Short:   "Pull an image from a registry into an image directory or an OCI image layout",
		Long:    pullLong,
		Example: pullExample,
		Args:    cli.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, ok := arch.ByName(architecture); !ok {
				return cli.Usagef("--arch is %q; it takes %s", architecture, strings.Join(arch.Names(), " or "))
			}
			return pull(cmd.Context(), cmd.OutOrStdout(), reg, args[0], architecture, args[1], layout)
		},
	}
	cmd.Flags().StringVar(&architecture, "arch", arch.Default, "architecture of the image to pull when the reference names an index: "+strings.Join(arch.Names(), " or "))
	cmd.Flags().BoolVar(&layout, "layout", false, "write the OCI layout the registry serves, whose manifest keeps its digest, instead of an image directory")
	reg.AddFlags(cmd.Flags())
	return cmd
}

// pull pulls the image ref into dir and prints the reference it resolved to, by digest. If ref is an
// index, it pulls the image for architecture.
func pull(ctx context.Context, stdout io.Writer, reg Registry, ref, architecture, dir string, layout bool) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	p, err := reg.Pull(ctx, ref, architecture, dir, layout)
	if err != nil {
		return err
	}
	switch {
	case p.Present:
		fmt.Fprintf(stdout, "%s holds %s already; nothing pulled\n", dir, p.Reference)
	case p.Reference == ref:
		fmt.Fprintf(stdout, "pulled %s into %s\n", ref, dir)
	default:
		fmt.Fprintf(stdout, "pulled %s as %s into %s\n", ref, p.Reference, dir)
	}
	return nil
}
