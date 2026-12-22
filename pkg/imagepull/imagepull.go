// Package imagepull pulls a chalkos image by tag or digest from a registry into a local directory.
// This is either an image directory like that from nix build, which works wherever one is expected,
// or the OCI layout from the registry, whose manifest keeps its digest.
//
// A pull checks the image like a node does: its header against its manifest and contract, every
// part against its digest, and the store against its hash tree. The files that a pull writes depend
// on the image's format; see formats.
package imagepull

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// Pulled is the image that a pull found for its reference.
type Pulled struct {
	// Reference is the image's repository with the digest of its manifest, repository@sha256:….
	Reference string
	Header    ociimage.Header
	// Present is set if the directory already had the image. The pull then did not change it.
	Present bool
}

// Directory pulls the image ref, a tag or digest, into dir as an image directory. This has the raw
// disk image with its repart-output.json, and every file of the contract: metadata.json, schemas/,
// repart.d/ and the optional files at its root. If ref is an index, it pulls the image for
// architecture. A tag is resolved once, and everything after that is fetched by digest.
//
// dir must not exist, be empty, or already have the same image. The last means that
// ociimage.FromDirectory reads it as an image with the same manifest digest, and the pull then does
// not change it. dir is only created once the whole image is written and checked. Everything is
// fetched through src.
func Directory(ctx context.Context, ref, architecture, dir string, src ociimage.Source) (Pulled, error) {
	return pull(ctx, ref, architecture, dir, src, false)
}

// Layout pulls the image ref, a tag or digest, into dir as an OCI image layout. The layout has
// every manifest of the image's format, byte for byte as in the registry, so they keep their
// digests when the layout is pushed. If ref is an index, the layout has only the image for
// architecture. dir must not exist, be empty, or already have the layout with the same digest, like
// Directory's dir.
func Layout(ctx context.Context, ref, architecture, dir string, src ociimage.Source) (Pulled, error) {
	return pull(ctx, ref, architecture, dir, src, true)
}

// pull reads the image ref and writes it to dir, unless dir already has it. It refuses a dir with
// another image. It writes an image directory, or the OCI layout if layout is set, using the entry
// for the image's format in formats.
func pull(ctx context.Context, ref, architecture, dir string, src ociimage.Source, layout bool) (Pulled, error) {
	a, err := ociimage.ReadFor(ctx, ref, architecture, []ociimage.Source{src})
	if err != nil {
		return Pulled{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	f, err := formatOf(a.Format)
	if err != nil {
		return Pulled{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	identity, write := f.directoryIdentity, f.writeDirectory
	if layout {
		identity, write = layoutIdentity, f.writeLayout
	}
	p := Pulled{Reference: a.Reference, Header: a.Header}
	if p.Present, err = holds(ctx, dir, a, identity); err != nil || p.Present {
		return p, err
	}
	if err := atomicfile.NewDir(dir, func(tmp string) error { return write(ctx, tmp, a, src) }); err != nil {
		return p, fmt.Errorf("pull %s: %w", a.Reference, err)
	}
	return p, nil
}

// holds reports whether dir already has a's image, by comparing the results of identity. If dir is
// empty, holds removes it so that the pull can create it again. It refuses a dir with any other
// content.
func holds(ctx context.Context, dir string, a *ociimage.Artifact, identity func(ctx context.Context, dir string, a *ociimage.Artifact) (string, string, error)) (bool, error) {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case len(entries) == 0:
		return false, os.Remove(dir)
	}
	got, want, err := identity(ctx, dir, a)
	if err != nil {
		return false, fmt.Errorf("%s is not empty and holds no image to compare with %s, so the pull leaves it alone: %w", dir, digestOf(a.Reference), err)
	}
	if got != want {
		return false, fmt.Errorf("%s holds the image %s, not %s; pull into a new or empty directory", dir, got, want)
	}
	return true, nil
}

// layoutIdentity returns the digest of the root manifest of the OCI layout at dir, and that of a.
func layoutIdentity(ctx context.Context, dir string, a *ociimage.Artifact) (string, string, error) {
	ms, err := ociimage.ReadLayout(ctx, dir)
	if err != nil {
		return "", "", err
	}
	d, err := ms.Root.Digest()
	return d.String(), digestOf(a.Reference), err
}

// diskIdentity returns the manifest digest that chalkbuild oci would give the image in the image
// directory dir, and that of a.
func diskIdentity(ctx context.Context, dir string, a *ociimage.Artifact) (string, string, error) {
	img, closeImage, err := ociimage.FromDirectory(ctx, dir)
	if err != nil {
		return "", "", err
	}
	defer closeImage()
	d, err := img.Digest()
	return d.String(), digestOf(a.Reference), err
}

// digestOf returns the digest in a repository@sha256:… reference.
func digestOf(ref string) string {
	_, d, _ := strings.Cut(ref, "@")
	return d
}
