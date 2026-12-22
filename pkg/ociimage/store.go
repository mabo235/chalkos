package ociimage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// RemoteStore returns a Store for the repository repo in a registry, accessed with options from
// Remote. Read and FetchManifests use it.
func RemoteStore(repo name.Repository, opts []remote.Option) Store {
	return remoteStore{repo: repo, opts: opts}
}

type remoteStore struct {
	repo name.Repository
	opts []remote.Option
}

func (s remoteStore) Image(ctx context.Context, d v1.Hash) (v1.Image, error) {
	desc, err := remote.Get(s.repo.Digest(d.String()), append(s.opts, remote.WithContext(ctx))...)
	if err != nil {
		return nil, err
	}
	return imageOf(desc)
}

// Referrers uses the registry's referrers API. If the registry has none, it reads the
// sha256-<digest> fallback tag, like remote.Referrers.
func (s remoteStore) Referrers(ctx context.Context, d v1.Hash, artifactType string) ([]v1.Descriptor, error) {
	idx, err := remote.Referrers(s.repo.Digest(d.String()), append(s.opts, remote.WithContext(ctx), remote.WithFilter("artifactType", artifactType))...)
	if err != nil {
		return nil, err
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	return ofArtifactType(im.Manifests, artifactType), nil
}

// hasBlobs asks the registry whether it has img's config and every layer that a push writes.
func (s remoteStore) hasBlobs(ctx context.Context, img v1.Image) (bool, error) {
	m, err := img.Manifest()
	if err != nil {
		return false, err
	}
	blobs := []v1.Hash{m.Config.Digest}
	for _, l := range m.Layers {
		if l.MediaType.IsDistributable() {
			blobs = append(blobs, l.Digest)
		}
	}
	for _, d := range blobs {
		l, err := remote.Layer(s.repo.Digest(d.String()), append(s.opts, remote.WithContext(ctx))...)
		if err != nil {
			return false, err
		}
		if ok, err := partial.Exists(l); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// ofArtifactType returns the descriptors with the given artifact type. It is needed because a
// registry may ignore the filter.
func ofArtifactType(descs []v1.Descriptor, artifactType string) []v1.Descriptor {
	var out []v1.Descriptor
	for _, d := range descs {
		if d.ArtifactType == artifactType {
			out = append(out, d)
		}
	}
	return out
}

// LayoutStore returns a Store for the OCI image layout with the index idx. This is either the
// layout of one image, as read by ReadLayout, or a directory with many images.
func LayoutStore(idx v1.ImageIndex) Store { return layoutStore{idx} }

type layoutStore struct{ idx v1.ImageIndex }

func (s layoutStore) Image(_ context.Context, d v1.Hash) (v1.Image, error) {
	im, err := s.idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	for _, desc := range im.Manifests {
		if desc.Digest == d {
			return layoutImage(s.idx, desc)
		}
	}
	return nil, fmt.Errorf("its index.json names no manifest %s", d)
}

// Referrers returns the entries of index.json with the given artifact type whose manifest has d as
// its subject. It skips entries whose manifest it cannot read, because in a layout of many images
// they may belong to another image. It returns their errors only if it finds no referrer.
func (s layoutStore) Referrers(_ context.Context, d v1.Hash, artifactType string) ([]v1.Descriptor, error) {
	im, err := s.idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var out []v1.Descriptor
	var unread []error
	for _, desc := range ofArtifactType(im.Manifests, artifactType) {
		img, err := layoutImage(s.idx, desc)
		var m *v1.Manifest
		if err == nil {
			m, err = img.Manifest()
		}
		if err != nil {
			unread = append(unread, fmt.Errorf("its index.json entry %s: %w", desc.Digest, err))
			continue
		}
		if m.Subject != nil && m.Subject.Digest == d {
			out = append(out, desc)
		}
	}
	if len(out) == 0 && len(unread) > 0 {
		return nil, errors.Join(unread...)
	}
	return out, nil
}

// layoutImage returns the image for desc from a layout's index. Its manifest and config are checked
// against their digests. Use VerifiedReader to check the layers.
func layoutImage(idx v1.ImageIndex, desc v1.Descriptor) (v1.Image, error) {
	if !desc.MediaType.IsImage() {
		return nil, fmt.Errorf("its index.json names %s, a %s, not an image manifest", desc.Digest, desc.MediaType)
	}
	img, err := idx.Image(desc.Digest)
	if err != nil {
		return nil, err
	}
	rawManifest, err := img.RawManifest()
	if err != nil {
		return nil, err
	}
	if err := checkBlobDigest(rawManifest, desc.Digest, desc.Size); err != nil {
		return nil, fmt.Errorf("its manifest %s %w", desc.Digest, err)
	}
	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return nil, err
	}
	if err := checkBlobDigest(config, m.Config.Digest, m.Config.Size); err != nil {
		return nil, fmt.Errorf("its config %w", err)
	}
	return img, nil
}
