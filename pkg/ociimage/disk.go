package ociimage

import (
	"context"
	"errors"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// DiskFormat stores a node image, which a machine boots. It is a single manifest with the artifact
// type application/vnd.chalkos.image.v1. The config is the header, and the layers are the store,
// hash tree, UKI, boot loader and contract. It is the default format: it is used for every platform
// that no other format names, including a flavor's own platforms.
var DiskFormat Format = diskFormat{}

type diskFormat struct{}

func (diskFormat) Name() string { return "disk" }

func (diskFormat) Describe() string {
	return "a node image: one manifest of the artifact type " + ArtifactType + " with the store, hash tree, UKI, boot loader and contract as layers"
}

// Platforms returns none, because the disk format is the default format (see FormatOfPlatform).
func (diskFormat) Platforms() []string { return nil }

func (diskFormat) Owns(m *v1.Manifest) bool { return m.ArtifactType == ArtifactType }

// Resolve reads the header and the contract, which are both in root; there are no referrers. Only
// this function requires a node image to have repart definitions. FromDirectory and the node's Pull
// use it to check an image.
func (diskFormat) Resolve(_ context.Context, _ Store, root v1.Image) (*Manifests, error) {
	h, err := ReadHeader(root)
	if err != nil {
		return nil, err
	}
	c, md, err := contractOf(root, h)
	if err != nil {
		return nil, err
	}
	// The disk is laid out with the contract's repart definitions.
	if len(c.Definitions) == 0 {
		return nil, errors.New("the contract has no repart.d/*.conf, by which an image of the disk format lays out its disk")
	}
	m, err := root.Manifest()
	if err != nil {
		return nil, err
	}
	cd, err := find(m, ContractType)
	if err != nil {
		return nil, err
	}
	return &Manifests{Format: DiskFormat, Root: root, Header: h, Contract: c, Metadata: md, ContractManifest: root, ContractDigest: cd.Digest}, nil
}

// SecureBoot returns true. A node image boots its UKI through its boot loader.
func (diskFormat) SecureBoot() bool { return true }

// BuildInputs returns none, because the image directory contains the whole image.
func (diskFormat) BuildInputs() []BuildInput { return nil }

// WriteBuild writes the layout of the image directory b.Dir, which contains the whole image.
func (diskFormat) WriteBuild(ctx context.Context, b Build, tmp string) error {
	img, closeImage, err := FromDirectory(ctx, b.Dir)
	if err != nil {
		return err
	}
	defer closeImage()
	ms, err := NewManifests(ctx, img)
	if err != nil {
		return err
	}
	_, err = FillLayout(ctx, ms, tmp)
	return err
}
