package chalkbuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/imagesign"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

func inspectCommand() *cobra.Command {
	var asJSON bool
	var cert string
	cmd := &cobra.Command{
		Use:     "inspect <layout dir>",
		Short:   "Report the image of an OCI image layout through its format",
		Long:    inspectLong,
		Example: inspectExample,
		Args:    cli.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("cert") && cert == "" {
				return cli.Usagef("--cert requires a PEM file")
			}
			return inspect(cmd.Context(), cmd.OutOrStdout(), args[0], cert, asJSON)
		},
	}
	cmd.Flags().StringVar(&cert, "cert", "", "verify the UKI and boot loader against the Secure Boot db certificates in this PEM file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as one JSON object")
	return cmd
}

// layoutReport is inspect's report about the image in a layout.
type layoutReport struct {
	Format                string           `json:"format"`
	Manifest              string           `json:"manifest"`
	Referrers             []referrerReport `json:"referrers"`
	ImageID               string           `json:"imageId"`
	Name                  string           `json:"name"`
	Platform              string           `json:"platform"`
	Architecture          string           `json:"architecture"`
	RootHash              string           `json:"rootHash"`
	ContractDigest        string           `json:"contractDigest"`
	MetadataVersion       int              `json:"metadataVersion"`
	Provenance            provenanceReport `json:"provenance"`
	SecureBootCapable     bool             `json:"secureBootCapable"`
	SignatureVerification string           `json:"signatureVerification"`
	MachineTrust          string           `json:"machineTrust"`
	// SecureBoot repeats SecureBootCapable under its original name, for release scripts.
	SecureBoot bool `json:"secureBoot"`
}

type provenanceReport struct {
	Revision string `json:"revision"`
	Tag      string `json:"tag"`
}

type referrerReport struct {
	Digest       string `json:"digest"`
	ArtifactType string `json:"artifactType"`
}

// inspect reports the layout's identity even when the requested verification fails.
func inspect(ctx context.Context, stdout io.Writer, dir, cert string, asJSON bool) error {
	ms, err := ociimage.ReadLayout(ctx, dir)
	if err != nil {
		return err
	}
	descs, err := ms.Descriptors()
	if err != nil {
		return err
	}
	h := ms.Header
	capable := ms.Format.SecureBoot()
	r := layoutReport{
		Format: ms.Format.Name(), Manifest: descs[0].Digest.String(), Referrers: []referrerReport{},
		ImageID: h.ImageID, Name: ms.Metadata.Name, Architecture: h.Architecture, Platform: h.Platform,
		RootHash: h.RootHash, ContractDigest: ms.ContractDigest.String(), MetadataVersion: ms.Metadata.SchemaVersion,
		Provenance: provenanceReport{Revision: h.Revision, Tag: h.Tag},
		SecureBoot: capable, SecureBootCapable: capable, SignatureVerification: "unknown", MachineTrust: "unknown",
	}
	var verifyErr error
	if !capable {
		r.SignatureVerification, r.MachineTrust = "notApplicable", "notApplicable"
		if cert != "" {
			verifyErr = fmt.Errorf("--cert requires a format with Secure Boot support")
		}
	} else if cert != "" {
		verifyErr = imagesign.VerifyLayout(ctx, ms, cert)
		switch {
		case verifyErr == nil:
			r.SignatureVerification = "verified"
		case errors.Is(verifyErr, imagesign.ErrSignatureRejected):
			r.SignatureVerification = "failed"
		}
	}
	for _, d := range descs[1:] {
		r.Referrers = append(r.Referrers, referrerReport{Digest: d.Digest.String(), ArtifactType: d.ArtifactType})
	}
	if asJSON {
		err = json.NewEncoder(stdout).Encode(r)
	} else {
		err = r.writeText(stdout, dir)
	}
	if err != nil {
		return err
	}
	return verifyErr
}

func (r layoutReport) writeText(stdout io.Writer, dir string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: an image of the %s format, manifest %s\n", dir, r.Format, r.Manifest)
	for _, ref := range r.Referrers {
		fmt.Fprintf(&b, "  referrer %s, %s\n", ref.Digest, ref.ArtifactType)
	}
	fmt.Fprintf(&b, "  image %q (%q), %q on %q, metadata v%d\n", r.Name, r.ImageID, r.Platform, r.Architecture, r.MetadataVersion)
	fmt.Fprintf(&b, "  root hash %s\n  contract %s\n", r.RootHash, r.ContractDigest)
	if r.Provenance.Revision != "" || r.Provenance.Tag != "" {
		fmt.Fprintf(&b, "  provenance: revision %q, tag %q\n", r.Provenance.Revision, r.Provenance.Tag)
	}
	if r.SecureBootCapable {
		fmt.Fprintf(&b, "  Secure Boot signing supported, signature verification %s, machine trust %s\n", r.SignatureVerification, r.MachineTrust)
	} else {
		b.WriteString("  Secure Boot signing, signature verification and machine trust do not apply\n")
	}
	_, err := io.WriteString(stdout, b.String())
	return err
}
