package deliver

import (
	"cmp"
	"errors"
	"io"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// Image is an image that an upgrade sends to a node. It adds to the engine's image the contract
// used to check the config, and the label used in the materials preflight. Close releases what
// reading the image opened.
type Image interface {
	engine.Image
	Contract() sdk.Contract
	Label() string
	Close() error
}

// Given is an image that a caller chooses for nodes in place of their pool's, as with --image and
// --pool of chalkctl upgrade. ImageName and Platform are the name and platform in its UKI.
type Given interface {
	Image
	ImageName() string
	Platform() string
}

// RegistryImage is an image of the cluster files in a registry, which the node pulls. Its header
// comes from the artifact's config and layers, and its contract from the contract layer. It is also
// a Given, so a caller such as a controller can use a registry image in place of a pool's.
type RegistryImage struct {
	header         *nodev1.ImageHeader
	contract       sdk.Contract
	reference      string
	source         *nodev1.ImageSource
	name, platform string
}

var _ Given = (*RegistryImage)(nil)

// OpenRegistryImage reads the node's image, named by nc, from its registry. Set bootLoader for an
// install, which also sends the boot loader. An upgrade does not.
func OpenRegistryImage(flavors flavor.Set, nc *fleet.NodeConfig, bootLoader bool) (*RegistryImage, error) {
	a, err := nc.Artifact()
	if err != nil {
		return nil, err
	}
	h, err := sdk.RegistryImageHeader(a, bootLoader)
	if err != nil {
		return nil, err
	}
	c, err := FleetContract(flavors, nc, a.Header.Platform)
	if err != nil {
		return nil, err
	}
	src := &nodev1.ImageSource{Source: &nodev1.ImageSource_Oci{Oci: &nodev1.RegistryImage{Reference: a.Reference}}}
	return &RegistryImage{
		header: h, contract: c, reference: a.Reference, source: src,
		name: a.Metadata.Name, platform: a.Header.Platform,
	}, nil
}

func (img *RegistryImage) Header() *nodev1.ImageHeader { return img.header }
func (img *RegistryImage) Source() *nodev1.ImageSource { return img.source }

// Size is how many bytes of the image follow its header.
func (img *RegistryImage) Size() uint64 {
	h := img.header
	return h.Store.GetSize() + h.HashTree.GetSize() + h.Uki.GetSize() + h.BootLoader.GetSize()
}

// Stream always fails, because the node pulls a registry image itself.
func (*RegistryImage) Stream() (io.Reader, func(), error) {
	return nil, nil, errors.New("the node pulls an image in a registry itself")
}

// Facts returns the flavor facts in the image's contract, or nil if it has none.
func (img *RegistryImage) Facts() []byte { return img.contract.Facts }

// Bundle returns the orchestration descriptor and hook table in the image's contract.
func (img *RegistryImage) Bundle() (*orchestration.Bundle, error) {
	return orchestration.Load(img.contract.Orchestration, img.contract.Hooks)
}

// Origin returns the image's reference.
func (img *RegistryImage) Origin() string { return img.reference }

// Name returns the display name of the image, from its root hash, revision and tag.
func (img *RegistryImage) Name() string {
	return statusview.ImageName(img.header.GetRootHash(), img.header.GetRevision(), img.header.GetTag())
}

// ImageName returns the image's name from its metadata.
func (img *RegistryImage) ImageName() string { return img.name }

// Platform returns the platform in the image's header.
func (img *RegistryImage) Platform() string { return img.platform }

// Contract returns what the image accepts as config.
func (img *RegistryImage) Contract() sdk.Contract { return img.contract }

// Label returns the image's name in the messages of the materials preflight, based on its
// reference.
func (img *RegistryImage) Label() string {
	return ImageLabel(cmp.Or(img.reference, "the image"), img.header.GetRootHash())
}

// Close does nothing, because reading the image left nothing open.
func (*RegistryImage) Close() error { return nil }
