package chalkbuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/imagesign"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

func signCommand() *cobra.Command {
	var key, cert string
	cmd := &cobra.Command{
		Use:     "sign <image dir or layout> <out dir>",
		Short:   "Sign a copy of an image directory or an OCI image layout for Secure Boot",
		Long:    signLong,
		Example: signExample,
		Args:    cli.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return sign(cmd.Context(), cmd.OutOrStdout(), key, cert, args)
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&key, "key", "", "PEM private key of the Secure Boot db signer")
	fs.StringVar(&cert, "cert", "", "PEM certificate of the Secure Boot db signer, which the signed copy is checked against")
	cmd.MarkFlagRequired("key")
	cmd.MarkFlagRequired("cert")
	return cmd
}

// sign signs a copy of the image directory or OCI image layout args[0] into args[1]. For a
// directory it prints each signed disk image, for a layout the digest of the new manifest.
func sign(ctx context.Context, stdout io.Writer, key, cert string, args []string) error {
	if key == "" || cert == "" {
		return cli.Usagef("sign needs --key and --cert")
	}
	// SignDirectory and SignLayout fail if the output's parent directory is missing. The layout
	// path in cluster files may have such a parent.
	if err := os.MkdirAll(filepath.Dir(args[1]), 0o755); err != nil {
		return err
	}
	if ociimage.IsLayout(args[0]) {
		digest, err := imagesign.SignLayout(ctx, args[0], args[1], key, cert)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed %s, manifest %s\n", args[1], digest)
		return nil
	}
	signed, err := imagesign.SignDirectory(ctx, args[0], args[1], key, cert)
	if err != nil {
		return err
	}
	for _, name := range signed {
		fmt.Fprintf(stdout, "signed %s\n", filepath.Join(args[1], name))
	}
	return nil
}
