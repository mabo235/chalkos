package deliver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource"
)

// Cluster is a cluster of cluster files as the front ends read it. It holds each node's config and
// the contract of its image. Each is read once and shared by goroutines that read nodes in
// parallel. The values of Secret documents come from the cluster's Resolver.
//
// Without cluster files the cluster is partial. It then has no name and no nodes of its own, and a
// command must name each node it reaches.
type Cluster struct {
	name    string
	fc      *fleet.Cluster
	flavors flavor.Set
	secrets secretsource.Resolver
	// Read, if set, is called with each image contract the cluster reads, once per node.
	// architecture is the node's. chalkctl uses it to keep the images' descriptors. Set it before
	// the first read.
	Read func(src fleet.ImageSource, architecture string, ct sdk.Contract)
	// mu guards configs and contracts.
	mu        sync.Mutex
	configs   map[string]*fleet.NodeConfig
	contracts map[string]sdk.Contract
}

var _ flavor.Cluster = (*Cluster)(nil)

// NewCluster returns the cluster fc of the cluster files. The contracts of its images link the
// validators of flavors. Secret documents take their values from secrets; if it is nil, a Secret
// that takes values from sources is refused. A nil fc gives the partial cluster without cluster
// files.
func NewCluster(fc *fleet.Cluster, flavors flavor.Set, secrets secretsource.Resolver) *Cluster {
	c := &Cluster{fc: fc, flavors: flavors, secrets: secrets, configs: map[string]*fleet.NodeConfig{}, contracts: map[string]sdk.Contract{}}
	if fc != nil {
		c.name = fc.Name()
	}
	return c
}

// Name is the cluster's name. It is empty for a partial cluster.
func (c *Cluster) Name() string { return c.name }

// Partial reports whether the cluster has no cluster files.
func (c *Cluster) Partial() bool { return c.fc == nil }

// Fleet returns the cluster of the cluster files, or nil for a partial cluster.
func (c *Cluster) Fleet() *fleet.Cluster { return c.fc }

// Flavors returns the flavors whose validators are linked into the images' contracts.
func (c *Cluster) Flavors() flavor.Set { return c.flavors }

// DesiredConfig returns the node's config, with the values of its Secrets read from the cluster's
// Resolver.
func (c *Cluster) DesiredConfig(name string) (*fleet.NodeConfig, error) {
	nc, err := c.Config(name)
	if err != nil {
		return nil, err
	}
	resolved, _, err := secretsource.Resolve(nc, c.secrets, false)
	return resolved, err
}

// CheckedConfig returns the node's config for a reader that decrypts nothing. Where the Resolver
// accepts a placeholder for a source, the Secret's key holds that placeholder and is listed in
// encrypted.
func (c *Cluster) CheckedConfig(name string) (_ *fleet.NodeConfig, encrypted []string, _ error) {
	nc, err := c.Config(name)
	if err != nil {
		return nil, nil, err
	}
	return secretsource.Resolve(nc, c.secrets, true)
}

// ImageContract returns the contract of the node's image in the cluster files. If goroutines read
// it at the same time, all of them get the contract that was stored first, and Read is called once.
func (c *Cluster) ImageContract(name string) (sdk.Contract, error) {
	c.mu.Lock()
	ct, ok := c.contracts[name]
	c.mu.Unlock()
	if ok {
		return ct, nil
	}
	nc, md, err := c.Image(name)
	if err != nil {
		return sdk.Contract{}, err
	}
	if err := c.SameFlavor(nc, md); err != nil {
		return sdk.Contract{}, err
	}
	ct, err = FleetContract(c.flavors, nc, md.Platform)
	if err != nil {
		return sdk.Contract{}, err
	}
	c.mu.Lock()
	if first, ok := c.contracts[name]; ok {
		c.mu.Unlock()
		return first, nil
	}
	c.contracts[name] = ct
	c.mu.Unlock()
	if c.Read != nil {
		c.Read(fleet.ImageSource{Directory: nc.ImageDir, OCI: nc.ImageOCI}, nc.Architecture, ct)
	}
	return ct, nil
}

// NodeNames returns the cluster's nodes, sorted. A partial cluster has none.
func (c *Cluster) NodeNames() []string {
	if c.Partial() {
		return nil
	}
	return c.fc.NodeNames()
}

// Documents returns the node's documents. They are not a copy, so callers must not change them.
func (c *Cluster) Documents(name string) ([]config.Document, error) {
	if c.Partial() {
		return nil, nil
	}
	nc, err := c.Config(name)
	if err != nil {
		return nil, err
	}
	return nc.Documents, nil
}

// Node returns an error for a node the cluster does not have. A partial cluster accepts every name.
func (c *Cluster) Node(name string) error {
	if c.Partial() || slices.Contains(c.NodeNames(), name) {
		return nil
	}
	return fmt.Errorf("the cluster %s has no node %s; its nodes are %s", c.name, name, strings.Join(c.NodeNames(), ", "))
}

// Config returns the node's config from the cluster files. It is read once.
func (c *Cluster) Config(name string) (*fleet.NodeConfig, error) {
	c.mu.Lock()
	nc, ok := c.configs[name]
	c.mu.Unlock()
	if ok {
		return nc, nil
	}
	nc, err := c.fc.Node(name)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// If another goroutine stored the config first, every caller shares that one.
	if first, ok := c.configs[name]; ok {
		return first, nil
	}
	c.configs[name] = nc
	return nc, nil
}

// Image returns the node's config from the cluster files and the metadata of its image.
func (c *Cluster) Image(name string) (*fleet.NodeConfig, schema.Metadata, error) {
	nc, err := c.Config(name)
	if err != nil {
		return nil, schema.Metadata{}, err
	}
	md, err := nc.Resolve()
	return nc, md, err
}

// CertNames returns the names for a node's certificate, taken from its config: its name, its
// hostname and its static addresses.
func (c *Cluster) CertNames(name string) (pki.NodeNames, error) {
	if c.Partial() {
		return pki.NodeNames{}, errors.New("a node certificate names the node's addresses, which cluster files give; pass --file")
	}
	nc, err := c.Config(name)
	if err != nil {
		return pki.NodeNames{}, err
	}
	return sdk.NodeNames(name, nc.Documents), nil
}

// SamePlatform refuses a node that runs an image for another platform than the image in its config.
// The config and the image would not fit the machine.
func (c *Cluster) SamePlatform(name, reported string) error {
	if c.Partial() {
		return nil
	}
	nc, md, err := c.Image(name)
	if err != nil {
		return err
	}
	if reported == md.Platform {
		return nil
	}
	return fmt.Errorf("%s runs an image built for %s, but its image %s is built for %s; changing a node's platform is a reinstall", name, reported, nc.ImageName, md.Platform)
}

// Delivery checks a node's config against the image described by ct, as the node would. An image
// for another platform than the node's is an error, because the node translates config for its
// image's platform. The image's name is not compared; the schemas decide. If the checks refuse the
// config, the error is marked as a refusal. A node missing from the cluster files is an ordinary
// error. Delivery also returns the documents it checked, with the values of their Secrets filled
// in.
func (c *Cluster) Delivery(ctx context.Context, name string, ct sdk.Contract) (sdk.Delivery, []config.Document, error) {
	return c.StageDelivery(ctx, nil, name, ct, nil)
}

// StageDelivery is Delivery for the config that a stage of a run gives the node. With patches, it
// reads the documents the node runs over conn and merges the patches in, using
// engine.IntermediateDocuments.
func (c *Cluster) StageDelivery(ctx context.Context, conn *client.Conn, name string, ct sdk.Contract, patches []orchestration.StagePatch) (sdk.Delivery, []config.Document, error) {
	return c.stageDelivery(ctx, Output{}, conn, name, ct, patches)
}

func (c *Cluster) stageDelivery(ctx context.Context, out Output, conn *client.Conn, name string, ct sdk.Contract, patches []orchestration.StagePatch) (sdk.Delivery, []config.Document, error) {
	if err := c.SamePlatform(name, ct.Platform); err != nil {
		return sdk.Delivery{}, nil, err
	}
	nc, err := c.DesiredConfig(name)
	if err != nil {
		return sdk.Delivery{}, nil, err
	}
	docs := nc.Documents
	if len(patches) > 0 {
		running, err := sdk.SlotConfig(ctx, conn, false)
		if err != nil {
			return sdk.Delivery{}, nil, flavor.Named(name, err)
		}
		if docs, err = engine.IntermediateDocuments(running, nc.Documents, patches); err != nil {
			return sdk.Delivery{}, nil, &flavor.NodeError{Node: name, Err: fmt.Errorf("the config of %s's stage: %w", name, err), Named: true, Refused: true}
		}
	}
	d, err := out.check(ctx, ct, nc.Name, docs)
	if err != nil {
		return sdk.Delivery{}, nil, &flavor.NodeError{Node: name, Err: fmt.Errorf("the config of %s: %w", name, err), Named: true, Refused: true}
	}
	return d, docs, nil
}

// SameFlavor refuses a pool's image whose metadata.json names another flavor than the cluster's.
func (c *Cluster) SameFlavor(nc *fleet.NodeConfig, md schema.Metadata) error {
	if c.Partial() || md.Flavor == c.fc.Spec.Flavor {
		return nil
	}
	return fmt.Errorf("Cluster %s: the image %s of MachinePool %s carries the flavor %s, not %s; every image of a cluster carries the cluster's flavor",
		c.name, nc.ImageName, nc.Pool, cmp.Or(md.Flavor, "none"), cmp.Or(c.fc.Spec.Flavor, "none"))
}

// FleetContract returns the contract of a node's image in the cluster files, for platform. It is
// read from the image's directory, or from the contract layer of an image in a registry.
func FleetContract(flavors flavor.Set, nc *fleet.NodeConfig, platform string) (sdk.Contract, error) {
	var c sdk.Contract
	var err error
	if nc.ImageOCI == "" {
		c, err = sdk.DirectoryContract(flavors, nc.ImageDir)
	} else {
		c, err = registryContract(flavors, nc)
	}
	c.Platform = platform
	return c, err
}

// registryContract reads the contract from the contract layer of a node's image in a registry.
func registryContract(flavors flavor.Set, nc *fleet.NodeConfig) (sdk.Contract, error) {
	a, err := nc.Artifact()
	if err != nil {
		return sdk.Contract{}, err
	}
	return sdk.ArtifactContract(flavors, a)
}

// Descriptor returns the compiled descriptor of the image that the cluster files give the node, or
// nil if it has none. It determines the node's roles when no flavor known to chalkctl declares
// roles.
func (c *Cluster) Descriptor(name string) (*orchestration.Compiled, error) {
	ct, err := c.ImageContract(name)
	if err != nil {
		return nil, err
	}
	b, err := orchestration.Load(ct.Orchestration, ct.Hooks)
	if err != nil || b == nil || b.Descriptor == nil {
		return nil, err
	}
	return orchestration.Compile(b)
}

// Bundle returns the orchestration descriptor and hook table that the cluster's images carry, or
// nil if they have none. A rotation of materials runs the flavor's hooks with it. All images of an
// architecture must carry the same one, so a rotation has to wait until an upgrade is finished. The
// bundles of different architectures must have the same PolicyDigest.
func (c *Cluster) Bundle() (*orchestration.Bundle, error) {
	var b *orchestration.Bundle
	first := ""
	digests := map[string]string{}
	for _, name := range c.NodeNames() {
		ct, err := c.ImageContract(name)
		if err != nil {
			return nil, err
		}
		architecture := arch.Default
		if c.fc != nil {
			architecture = c.fc.Architecture(name)
		}
		d := orchestration.Digest(ct.Orchestration, ct.Hooks)
		known, ok := digests[architecture]
		if ok && known == d {
			continue
		}
		digests[architecture] = d
		next, err := orchestration.Load(ct.Orchestration, ct.Hooks)
		if err != nil {
			return nil, fmt.Errorf("the image of %s: %w", name, err)
		}
		switch {
		case first == "":
			first, b = name, next
		case ok || !samePolicy(b, next):
			return nil, fmt.Errorf("the images of %s and %s carry different orchestration descriptors; rotate once every node of cluster %s runs one image", first, name, c.name)
		}
	}
	return b, nil
}

// samePolicy reports whether the bundles of two architectures orchestrate a run in the same way.
func samePolicy(a, b *orchestration.Bundle) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Digest == b.Digest || a.PolicyDigest != "" && a.PolicyDigest == b.PolicyDigest
}
