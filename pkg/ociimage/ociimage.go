// Package ociimage reads and writes chalkos images as OCI manifests, in the formats listed in
// Formats.
//
// A node image uses the disk format. It is one image manifest with the artifact type
// application/vnd.chalkos.image.v1. Its config is the image's header. Its layers are the store,
// hash tree, UKI, boot loader and contract, stored uncompressed. Its annotations are those from
// metadata.json.
//
// A container image uses the container format. It is a runnable image with its contract as an OCI
// referrer of the artifact type application/vnd.chalkos.image.contract.v1.
//
// Layers are found by media type, not by position.
package ociimage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// ArtifactType is the artifact type of a node image's manifest, in the disk format.
const ArtifactType = "application/vnd.chalkos.image.v1"

// ContractArtifactType is the artifact type of a container image's contract artifact. That artifact
// is a referrer of the runnable image, with the header as config and the contract as its only
// layer.
const ContractArtifactType = "application/vnd.chalkos.image.contract.v1"

// Annotations of a container image's runnable manifest:
//
//   - The format distinguishes it from other images that name a chalkos image, such as a KubeVirt
//     containerDisk.
//   - The digest of the contract layer pins the only contract referrer that a reader accepts.
//   - The name and root hash are those of the chalkos image, and the contract must describe the
//     same image.
const (
	FormatAnnotation   = "dev.chalkos.image.format"
	ContractAnnotation = "dev.chalkos.image.contract"
	NameAnnotation     = "dev.chalkos.image.name"
	RootHashAnnotation = "dev.chalkos.image.root-hash"
)

// The media types of a chalkos image's config and layers.
const (
	HeaderType     types.MediaType = "application/vnd.chalkos.image.header.v1+json"
	StoreType      types.MediaType = "application/vnd.chalkos.image.store.v1"
	HashTreeType   types.MediaType = "application/vnd.chalkos.image.hash-tree.v1"
	UKIType        types.MediaType = "application/vnd.chalkos.image.uki.v1"
	BootLoaderType types.MediaType = "application/vnd.chalkos.image.boot-loader.v1"
	ContractType   types.MediaType = "application/vnd.chalkos.image.contract.v1.tar"
)

// layerTypes are the media types of a node image's layers in the order that BuildDisk writes them.
var layerTypes = []types.MediaType{StoreType, HashTreeType, UKIType, BootLoaderType, ContractType}

// contractLayerTypes are the media types of a contract artifact's layers.
var contractLayerTypes = []types.MediaType{ContractType}

// Header is the config of a chalkos image. It identifies the image and what it runs on.
type Header struct {
	// ImageID is the image's ID, from its os-release.
	ImageID string `json:"imageId"`
	// RootHash is the verity root hash of the image's store, in lower-case hex.
	RootHash string `json:"rootHash"`
	// Architecture is the architecture the image runs on, in systemd's spelling: x86-64 or arm64.
	Architecture string `json:"architecture"`
	// Platform is the platform the image is built for, such as metal or kvm.
	Platform string `json:"platform"`
	// Revision and Tag are the git revision and tag the image was built from, from its
	// metadata.json. They are empty if the build had none.
	Revision string `json:"revision"`
	Tag      string `json:"tag"`
}

// check refuses a header without an image ID, architecture or platform, or whose root hash is not
// 64 lower-case hex digits.
func (h Header) check() error {
	switch {
	case h.ImageID == "" || h.Architecture == "" || h.Platform == "":
		return fmt.Errorf("its header names no image ID, architecture or platform: %+v", h)
	case !schema.IsRootHash(h.RootHash):
		return fmt.Errorf("its header names the root hash %q, which is not 64 lower-case hex digits", h.RootHash)
	}
	return nil
}

// Blob is the content of a layer: its media type, size and digest, and a way to read it.
type Blob struct {
	MediaType types.MediaType
	Size      int64
	Digest    v1.Hash
	Open      func() (io.ReadCloser, error)
}

// newBlob returns a blob for the content from open. It reads the content once to compute the size
// and digest.
func newBlob(mediaType types.MediaType, open func() (io.ReadCloser, error)) (Blob, error) {
	r, err := open()
	if err != nil {
		return Blob{}, err
	}
	defer r.Close()
	digest, size, err := v1.SHA256(r)
	if err != nil {
		return Blob{}, err
	}
	return Blob{MediaType: mediaType, Size: size, Digest: digest, Open: open}, nil
}

// BytesBlob returns a blob with the content data.
func BytesBlob(mediaType types.MediaType, data []byte) Blob {
	digest, size, _ := v1.SHA256(bytes.NewReader(data))
	return Blob{MediaType: mediaType, Size: size, Digest: digest, Open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}}
}

// FileBlob returns a blob with the content of a file.
func FileBlob(mediaType types.MediaType, path string) (Blob, error) {
	return newBlob(mediaType, func() (io.ReadCloser, error) { return os.Open(path) })
}

// SectionBlob returns a blob with a section of a file, such as the store in a raw image.
func SectionBlob(mediaType types.MediaType, s *io.SectionReader) (Blob, error) {
	return newBlob(mediaType, func() (io.ReadCloser, error) {
		return io.NopCloser(io.NewSectionReader(s, 0, s.Size())), nil
	})
}

// BuildDisk returns a node image in the disk format, made from the header, the manifest's
// annotations and the blobs of its layers.
func BuildDisk(h Header, annotations map[string]string, store, hashTree, uki, bootLoader, contract Blob) (v1.Image, error) {
	if err := h.check(); err != nil {
		return nil, fmt.Errorf("the image: %w", err)
	}
	config, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	return build(ArtifactType, config, annotations, layerTypes, []Blob{store, hashTree, uki, bootLoader, contract}, nil)
}

// BuildContract returns the contract artifact of a container image, with the header, the manifest's
// annotations and the contract layer. It refers to subject, the runnable image's manifest.
// NewManifests and Resolve check that the header's platform belongs to the container format.
func BuildContract(h Header, annotations map[string]string, contract Blob, subject v1.Descriptor) (v1.Image, error) {
	if err := h.check(); err != nil {
		return nil, fmt.Errorf("the contract: %w", err)
	}
	config, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	return build(ContractArtifactType, config, annotations, contractLayerTypes, []Blob{contract}, &subject)
}

// Replace returns img with the given blobs replacing the layers of the same media types. The
// config, annotations and other layers stay the same. It refuses an img with any layer other than
// the five known ones.
func Replace(img v1.Image, blobs ...Blob) (v1.Image, error) {
	if _, err := ReadHeader(img); err != nil {
		return nil, err
	}
	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}
	if len(m.Layers) != len(layerTypes) {
		return nil, fmt.Errorf("it has %d layers, not the %d of a chalkos image", len(m.Layers), len(layerTypes))
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return nil, err
	}
	layers := make([]Blob, len(layerTypes))
	for i, mt := range layerTypes {
		if j := slices.IndexFunc(blobs, func(b Blob) bool { return b.MediaType == mt }); j >= 0 {
			layers[i] = blobs[j]
			continue
		}
		l, err := Layer(img, mt)
		if err != nil {
			return nil, err
		}
		digest, err := l.Digest()
		if err != nil {
			return nil, err
		}
		size, err := l.Size()
		if err != nil {
			return nil, err
		}
		layers[i] = Blob{MediaType: mt, Size: size, Digest: digest, Open: l.Compressed}
	}
	return build(ArtifactType, config, m.Annotations, layerTypes, layers, nil)
}

// build returns an image with the given artifact type, config, annotations and layers. kinds
// contains the layers' media types in order. The image refers to subject unless that is nil.
func build(artifactType string, config []byte, annotations map[string]string, kinds []types.MediaType, layers []Blob, subject *v1.Descriptor) (v1.Image, error) {
	if len(layers) != len(kinds) {
		return nil, fmt.Errorf("%d layers, not the %d of %s", len(layers), len(kinds), artifactType)
	}
	configDigest, configSize, err := v1.SHA256(bytes.NewReader(config))
	if err != nil {
		return nil, err
	}
	m := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		ArtifactType:  artifactType,
		Config:        v1.Descriptor{MediaType: HeaderType, Size: configSize, Digest: configDigest},
		Annotations:   annotations,
		Subject:       subject,
	}
	a := &artifact{config: config, blobs: map[v1.Hash]Blob{}}
	for i, b := range layers {
		if b.MediaType != kinds[i] {
			return nil, fmt.Errorf("layer %d is of the media type %s, not %s", i, b.MediaType, kinds[i])
		}
		if _, dup := a.blobs[b.Digest]; dup {
			return nil, fmt.Errorf("two layers share the digest %s", b.Digest)
		}
		m.Layers = append(m.Layers, v1.Descriptor{MediaType: b.MediaType, Size: b.Size, Digest: b.Digest})
		a.blobs[b.Digest] = b
	}
	if a.manifest, err = json.Marshal(m); err != nil {
		return nil, err
	}
	return partial.CompressedToImage(a)
}

// artifact implements go-containerregistry's image interface for a chalkos image.
type artifact struct {
	config, manifest []byte
	blobs            map[v1.Hash]Blob
}

func (a *artifact) MediaType() (types.MediaType, error) { return types.OCIManifestSchema1, nil }
func (a *artifact) RawConfigFile() ([]byte, error)      { return a.config, nil }
func (a *artifact) RawManifest() ([]byte, error)        { return a.manifest, nil }

func (a *artifact) LayerByDigest(h v1.Hash) (partial.CompressedLayer, error) {
	b, ok := a.blobs[h]
	if !ok {
		return nil, fmt.Errorf("the image has no layer %s", h)
	}
	return layer{b}, nil
}

// layer implements go-containerregistry's layer interface for a blob.
type layer struct{ b Blob }

func (l layer) Digest() (v1.Hash, error)            { return l.b.Digest, nil }
func (l layer) Size() (int64, error)                { return l.b.Size, nil }
func (l layer) MediaType() (types.MediaType, error) { return l.b.MediaType, nil }
func (l layer) Compressed() (io.ReadCloser, error)  { return l.b.Open() }

// ReadHeader checks that img is a node image's manifest and returns its header. The manifest must
// have the disk format's artifact type and one layer of each of its media types.
func ReadHeader(img v1.Image) (Header, error) { return readHeader(img, ArtifactType, layerTypes) }

// ReadContractHeader checks that img is a container image's contract artifact and returns its
// header.
func ReadContractHeader(img v1.Image) (Header, error) {
	return readHeader(img, ContractArtifactType, contractLayerTypes)
}

// readHeader checks that img's manifest has the given artifact type, a header as config and one
// layer of each of kinds. It returns the header.
func readHeader(img v1.Image, artifactType string, kinds []types.MediaType) (Header, error) {
	m, err := img.Manifest()
	if err != nil {
		return Header{}, err
	}
	if m.ArtifactType != artifactType || m.Config.MediaType != HeaderType {
		return Header{}, fmt.Errorf("its artifact type is %q and its config's media type %q, not %s and %s", m.ArtifactType, m.Config.MediaType, artifactType, HeaderType)
	}
	for _, mt := range kinds {
		if _, err := find(m, mt); err != nil {
			return Header{}, err
		}
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return Header{}, err
	}
	var h Header
	if err := json.Unmarshal(config, &h); err != nil {
		return Header{}, fmt.Errorf("its header: %w", err)
	}
	if err := h.check(); err != nil {
		return Header{}, err
	}
	return h, nil
}

// Layer returns img's layer of the given media type.
func Layer(img v1.Image, mediaType types.MediaType) (v1.Layer, error) {
	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}
	d, err := find(m, mediaType)
	if err != nil {
		return nil, err
	}
	return img.LayerByDigest(d.Digest)
}

// find returns the manifest's only layer of the given media type.
func find(m *v1.Manifest, mediaType types.MediaType) (v1.Descriptor, error) {
	var found []v1.Descriptor
	for _, l := range m.Layers {
		if l.MediaType == mediaType {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		return v1.Descriptor{}, fmt.Errorf("it has %d layers of the media type %s, not one", len(found), mediaType)
	}
	return found[0], nil
}
