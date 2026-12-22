package imagepull

import (
	"context"
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// format says how to pull images of an ociimage format.
type format struct {
	// writeDirectory writes the image directory for a into tmp.
	writeDirectory func(ctx context.Context, tmp string, a *ociimage.Artifact, src ociimage.Source) error
	// directoryIdentity returns an identity for the image in the image directory dir and one for a,
	// so that a pull can compare them.
	directoryIdentity func(ctx context.Context, dir string, a *ociimage.Artifact) (got, want string, err error)
	// checkLayout does further checks on the layout of a in tmp, besides those of its digests. It
	// is optional.
	checkLayout func(tmp string, a *ociimage.Artifact) error
}

// formats has an entry for each format of ociimage.Formats. A new format there needs an entry here,
// which TestEveryFormatPulls checks.
var formats = map[ociimage.Format]format{
	ociimage.DiskFormat:      {writeDirectory: writeDirectory, directoryIdentity: diskIdentity, checkLayout: checkDiskLayout},
	ociimage.ContainerFormat: {writeDirectory: writeContractDirectory, directoryIdentity: contractIdentity},
}

// formatOf returns the entry for the format f.
func formatOf(f ociimage.Format) (format, error) {
	h, ok := formats[f]
	if !ok {
		return format{}, fmt.Errorf("a pull writes no image of the %s format", f.Name())
	}
	return h, nil
}

// writeLayout writes the layout of a's image into tmp, with every manifest of its format unchanged
// from the registry. It then runs the format's checkLayout.
func (f format) writeLayout(ctx context.Context, tmp string, a *ociimage.Artifact, src ociimage.Source) error {
	ms, err := ociimage.FetchManifests(ctx, a.Reference, src)
	if err != nil {
		return err
	}
	if _, err := ociimage.FillLayout(ctx, ms, tmp); err != nil {
		return err
	}
	if f.checkLayout == nil {
		return nil
	}
	return f.checkLayout(tmp, a)
}
