package ociimage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/arch"
)

// platformOf returns the platform an index entry has for images of the architecture.
func platformOf(a arch.Arch) *v1.Platform {
	return &v1.Platform{OS: "linux", Architecture: a.GOARCH}
}

// selectManifest returns the entry of the index for the architecture, such as x86-64. The error
// for a missing entry lists the architectures the index has.
func selectManifest(im *v1.IndexManifest, architecture string) (v1.Descriptor, error) {
	want, ok := arch.ByName(architecture)
	if !ok {
		return v1.Descriptor{}, fmt.Errorf("chalkos builds no images for the architecture %q", architecture)
	}
	var found []v1.Descriptor
	var others []string
	for _, d := range im.Manifests {
		if !d.MediaType.IsImage() || d.Platform == nil || d.Platform.OS != "linux" {
			continue
		}
		a, ok := arch.ByGOARCH(d.Platform.Architecture)
		switch {
		case !ok:
		case a.Name == want.Name:
			found = append(found, d)
		default:
			others = append(others, a.Name)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if len(others) == 0 {
			return v1.Descriptor{}, errors.New("its index holds no image for an architecture chalkos supports")
		}
		slices.Sort(others)
		return v1.Descriptor{}, fmt.Errorf("its index holds no image for %s, only for %s", want.Name, strings.Join(slices.Compact(others), ", "))
	default:
		return v1.Descriptor{}, fmt.Errorf("its index holds %d images for %s", len(found), want.Name)
	}
}

// PushIndex joins images that are already in ref's repository into one index and pushes it under
// the tag ref. Each image is given by tag or digest and keeps its digest. All of them must be the
// same image, built from the same revision for different architectures. PushIndex returns the
// index's reference by digest.
func PushIndex(ctx context.Context, ref string, images []string, src Source) (string, error) {
	fail := func(err error) (string, error) { return "", fmt.Errorf("push the index %s: %w", ref, err) }
	r, err := ParseReference(ref)
	if err != nil {
		return "", err
	}
	tag, ok := r.(name.Tag)
	if !ok {
		return fail(errors.New("name it by a tag; its digest follows from the images"))
	}
	if len(images) == 0 {
		return fail(errors.New("it needs at least one image"))
	}
	s, err := newSource(tag, src)
	if err != nil {
		return fail(err)
	}
	idx := v1.IndexManifest{SchemaVersion: 2, MediaType: types.OCIImageIndex}
	var first *Artifact
	seen := map[string]string{}
	for _, image := range images {
		ir, err := ParseReference(image)
		if err != nil {
			return "", err
		}
		if ir.Context().Name() != tag.Context().Name() {
			return fail(fmt.Errorf("the image %s is in another repository; push it to %s first", image, tag.Context()))
		}
		a, desc, err := readEntry(ctx, ir, src)
		if err != nil {
			return fail(err)
		}
		if first == nil {
			first = a
		} else if err := sameBuild(first, a); err != nil {
			return fail(fmt.Errorf("%s and %s are different images: %w", images[0], image, err))
		}
		ar, ok := arch.ByName(a.Header.Architecture)
		if !ok {
			return fail(fmt.Errorf("%s is built for the unknown architecture %q", image, a.Header.Architecture))
		}
		if other, ok := seen[ar.Name]; ok {
			return fail(fmt.Errorf("%s and %s are both built for %s", other, image, ar.Name))
		}
		seen[ar.Name] = image
		desc.Platform = platformOf(ar)
		idx.Manifests = append(idx.Manifests, desc)
	}
	// The order of the arguments must not change the digest.
	slices.SortFunc(idx.Manifests, func(a, b v1.Descriptor) int {
		return strings.Compare(a.Platform.Architecture, b.Platform.Architecture)
	})
	raw, err := json.Marshal(idx)
	if err != nil {
		return fail(err)
	}
	p, err := remote.NewPusher(s.opts...)
	if err != nil {
		return fail(err)
	}
	if err := p.Put(ctx, s.ref, rawIndex(raw)); err != nil {
		return fail(err)
	}
	d, _, err := v1.SHA256(strings.NewReader(string(raw)))
	if err != nil {
		return fail(err)
	}
	return tag.Context().Digest(d.String()).String(), nil
}

// readEntry reads the image r and returns it with its descriptor for an index. The descriptor has
// no platform yet.
func readEntry(ctx context.Context, r name.Reference, src Source) (*Artifact, v1.Descriptor, error) {
	s, err := newSource(r, src)
	if err != nil {
		return nil, v1.Descriptor{}, err
	}
	desc, err := s.puller.Get(ctx, s.ref)
	if err != nil {
		return nil, v1.Descriptor{}, err
	}
	img, err := imageOf(desc)
	if err != nil {
		return nil, v1.Descriptor{}, fmt.Errorf("%s: %w", r, err)
	}
	ms, err := Resolve(ctx, RemoteStore(s.ref.Context(), s.opts), img)
	if err != nil {
		return nil, v1.Descriptor{}, fmt.Errorf("%s: %w", r, err)
	}
	a, err := artifactOf(r.Context(), ms)
	if err != nil {
		return nil, v1.Descriptor{}, fmt.Errorf("%s: %w", r, err)
	}
	m, err := img.Manifest()
	if err != nil {
		return nil, v1.Descriptor{}, err
	}
	return a, v1.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest, Size: desc.Size, ArtifactType: m.ArtifactType}, nil
}

// sameBuild returns an error if two images differ in more than their architecture.
func sameBuild(a, b *Artifact) error {
	for _, f := range []struct{ what, a, b string }{
		{"ID", a.Header.ImageID, b.Header.ImageID},
		{"name", a.Metadata.Name, b.Metadata.Name},
		{"platform", a.Header.Platform, b.Header.Platform},
		{"flavor", a.Metadata.Flavor, b.Metadata.Flavor},
		{"revision", a.Header.Revision, b.Header.Revision},
		{"tag", a.Header.Tag, b.Header.Tag},
	} {
		if f.a != f.b {
			return fmt.Errorf("the %s is %q in one and %q in the other", f.what, f.a, f.b)
		}
	}
	return nil
}
