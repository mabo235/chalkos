package chalkctl

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// cluster is the cluster chalkctl operates on. It adds chalkctl's needs to deliver.Cluster, which
// reads each node's config and the contract of its image once. Without cluster files it is partial
// and has no name; each command then names its node, and --address says where to reach it.
type cluster struct {
	*deliver.Cluster
	// name is the embedded cluster's Name as a field, for chalkctl's unit tests. docs are the
	// cluster files, used to find a node's cluster and the file that declares it.
	name string
	docs *fleet.Documents
	// flavors are the SDK flavors of the plugins chalkctl knows.
	flavors sdkflavor.Set
	// cache keeps the descriptors of the images that were read.
	cache descriptorCache
}

// loadCluster reads the cluster files from --file, the context or else ./chalkos.yaml, and returns
// the cluster that chooseCluster picks for the nodes. Without cluster files the cluster is partial.
// A flavor may refuse the nodes together, for example when their configs disagree on something that
// must be the same on all of them.
func (a *app) loadCluster(ctx context.Context, f flavor.ClusterFlags, nodes ...string) (*cluster, error) {
	docs, err := a.loadDocuments(ctx, f)
	if err != nil || docs == nil {
		return a.partialCluster(), err
	}
	fc, err := chooseCluster(docs, f, nodes)
	if err != nil {
		return nil, err
	}
	c := a.clusterOf(ctx, docs, fc)
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", docs.Display(fc.Path), err)
	}
	return c, nil
}

// partialCluster returns the cluster to use without cluster files.
func (a *app) partialCluster() *cluster {
	return &cluster{Cluster: deliver.NewCluster(nil, a.sdk, nil), flavors: a.sdk, cache: a.descriptorCache()}
}

// clusterOf returns the cluster fc of the cluster files docs without checking it. chalkctl's
// flavors filter each node's documents. The descriptors of the images it reads are cached.
func (a *app) clusterOf(ctx context.Context, docs *fleet.Documents, fc *fleet.Cluster) *cluster {
	cache := a.descriptorCache()
	d := deliver.NewCluster(fc, a.sdk, resolverIn(ctx))
	d.Read = cache.remember
	return &cluster{Cluster: d, name: fc.Name(), docs: docs, flavors: a.sdk, cache: cache}
}

// These are short names for deliver.Cluster's Config, Image, ImageContract, StageDelivery and
// FixedAcross.
func (c *cluster) config(name string) (*fleet.NodeConfig, error) { return c.Config(name) }
func (c *cluster) image(name string) (*fleet.NodeConfig, schema.Metadata, error) {
	return c.Image(name)
}
func (c *cluster) imageContractOf(name string) (sdk.Contract, error) { return c.ImageContract(name) }
func (c *cluster) stageDeliveryFor(ctx context.Context, conn *client.Conn, name string, ct sdk.Contract, patches []orchestration.StagePatch) (sdk.Delivery, []config.Document, error) {
	return c.StageDelivery(ctx, conn, name, ct, patches)
}
func (c *cluster) fixedAcross(ct sdk.Contract, name string, others []string) ([]string, error) {
	return c.FixedAcross(ct, name, others)
}

// check returns an error when a flavor refuses the cluster's nodes together.
func (c *cluster) check() error {
	for _, cc := range sdkflavor.Hooks[sdkflavor.ClusterChecks](c.flavors) {
		if err := cc.CheckCluster(c); err != nil {
			return err
		}
	}
	return nil
}

// RequireNodes refuses a partial cluster for a command that needs the nodes' config.
func (c *cluster) RequireNodes(command string) error {
	if c.Partial() {
		return fmt.Errorf("%s needs cluster files, which give the cluster's nodes and their config; pass --file", command)
	}
	return nil
}

// fleetImage returns the node's config from the cluster files, which contains the directory or
// registry reference of its image.
func (c *cluster) fleetImage(name string) (*fleet.NodeConfig, error) {
	if c.Partial() {
		return nil, errors.New("the image comes from --image without cluster files, which name the nodes' images; pass --file")
	}
	return c.Config(name)
}

// sameBuild refuses an image whose store has another root hash than the metadata.json in the node's
// image directory.
func (c *cluster) sameBuild(name string, img *diskImage) error {
	nc, md, err := c.Image(name)
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(img.Store.RootHash); got != md.RootHash {
		return fmt.Errorf("%s: metadata.json names the root hash %s, but the image's store has %s; rebuild the image or link its directory again", nc.ImageDir, md.RootHash, got)
	}
	return nil
}

// address returns the address of a node's chalkd and where it was found: --address, or else the
// cluster files.
func (c *cluster) address(flagValue, name string) (addr, source string, err error) {
	if flagValue != "" {
		return flagValue, "--address", nil
	}
	if c.Partial() {
		return "", "", fmt.Errorf("no cluster files name the address of %s; pass --address, or --file", name)
	}
	file := c.docs.Display(c.Fleet().DeclaredIn(name))
	if a := c.Fleet().Pool(name).Spec.Machines[name].Address; a != "" {
		return a, "the cluster files " + file, nil
	}
	return "", "", fmt.Errorf("the cluster files %s name no address of %s; pass --address", file, name)
}

// errEncryptedSources means that a node's config takes Secret values from sops or age sources, so
// its version is unknown without decrypting them.
var errEncryptedSources = errors.New("the config takes Secret values from sops or age sources")

// version returns the version of the config chalkctl delivers to a node, without decrypting
// anything. It returns errEncryptedSources when the config takes Secret values from sops or age
// sources.
func (c *cluster) version(name string) (string, error) {
	nc, encrypted, err := c.CheckedConfig(name)
	if err != nil {
		return "", err
	}
	if len(encrypted) > 0 {
		return "", errEncryptedSources
	}
	e, err := config.Encode(nc.Documents)
	if err != nil {
		return "", err
	}
	return e.Version, nil
}
