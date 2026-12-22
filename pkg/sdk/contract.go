package sdk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Contract describes the config an image accepts. It holds the image's platform, the schemas and
// rules of its kinds, its flavor's facts and the managed materials its flavor declares. Build it
// with NewContract, SchemaContract, NodeContract or ArtifactContract, which also take the flavors
// whose validators are linked. A Contract literal has no linked validators.
type Contract struct {
	// Platform is the platform the image was built for. Config is translated for it.
	Platform string
	// Name is the image's name from its os-release. It is empty when the source of the contract
	// does not include it: an image directory has the name in metadata.json instead.
	Name string
	// Image holds the schemas and their rules. The schema files are what a node is sent.
	Image *imagecontract.Contract
	// Facts is the image's flavor-facts.json, or nil when its flavor has none.
	Facts []byte
	// Orchestration and Hooks are the image's orchestration.json and hooks.json, or nil when it has
	// none. DescriptorDigest is the digest over both, and empty when the image has neither.
	Orchestration, Hooks []byte
	DescriptorDigest     string
	// Secrets is the image's secrets.json, which declares its flavor's managed materials. It is nil
	// when the image has no such file. An empty file gives an empty slice, which Declarations
	// refuses.
	Secrets []byte
	// flavors are the flavors given to NewContract. Their validators are linked into the checks.
	flavors flavor.Set
}

// NewContract returns the contract of image, including the flavor facts that image holds. The
// contract keeps flavors for its checks.
func NewContract(flavors flavor.Set, image *imagecontract.Contract) Contract {
	return Contract{Image: image, Facts: image.FlavorFacts, Secrets: image.Secrets, flavors: flavors}
}

// SchemaContract returns the contract of an image with the given schemas and facts. facts is the
// image's flavor-facts.json, or nil when it has none.
func SchemaContract(flavors flavor.Set, schemas map[string][]byte, facts []byte) (Contract, error) {
	image, err := imagecontract.FromSchemas(schemas)
	if err != nil {
		return Contract{}, err
	}
	if facts != nil {
		if err := imagecontract.CheckFlavorFacts(facts); err != nil {
			return Contract{}, err
		}
		image.FlavorFacts = facts
	}
	return NewContract(flavors, image), nil
}

// NodeContract asks the node behind conn for the contract of the image it runs. Errors call the
// node by name.
func NodeContract(ctx context.Context, conn *client.Conn, flavors flavor.Set, name string) (Contract, error) {
	return nodeContract(ctx, conn, flavors, name, false)
}

// StagedContract asks the node behind conn for the contract of the image staged in its inactive
// slot. Errors call the node by name.
func StagedContract(ctx context.Context, conn *client.Conn, flavors flavor.Set, name string) (Contract, error) {
	return nodeContract(ctx, conn, flavors, name, true)
}

func nodeContract(ctx context.Context, conn *client.Conn, flavors flavor.Set, name string, staged bool) (Contract, error) {
	which := "runs"
	if staged {
		which = "has staged"
	}
	resp, err := conn.Contract(ctx, &nodev1.ContractRequest{Staged: staged})
	if err != nil {
		return Contract{}, fmt.Errorf("ask %s for the schemas of the image it %s: %w", name, which, err)
	}
	c, err := SchemaContract(flavors, resp.Schemas, resp.FlavorFacts)
	if err != nil {
		return Contract{}, fmt.Errorf("the schemas of the image %s %s: %w", name, which, err)
	}
	c.Platform, c.Name = resp.Platform, resp.Image
	c.Orchestration, c.Hooks, c.DescriptorDigest = resp.Orchestration, resp.Hooks, resp.DescriptorDigest
	c.Secrets = resp.Secrets
	return c, nil
}

// Checker returns a checker that checks config as the node would, including the validators linked
// by the contract's flavors. It does not cover rendering, effects, the validators of extensions or
// rules that read facts, because those need image programs that only the node can run.
func (c Contract) Checker() (check.Image, error) {
	set, err := c.Image.Rules()
	if err != nil {
		return check.Image{}, fmt.Errorf("the image's rules: %w", err)
	}
	t := config.Target{Platform: c.Platform}
	var linked check.Linked
	for _, p := range flavor.Hooks[flavor.Validators](c.flavors) {
		linked = append(linked, p.Validators(c.Image.Schemas)...)
	}
	return check.Image{Schemas: c.Image.Schemas, Target: t, ChangeRules: set, Validators: linked}, nil
}

// ArtifactContract returns the contract from the contract layer of an image in a registry. Its
// platform is the one in the image's header.
func ArtifactContract(flavors flavor.Set, a *ociimage.Artifact) (Contract, error) {
	c, err := SchemaContract(flavors, a.Contract.Schemas, a.Contract.FlavorFacts)
	if err != nil {
		return Contract{}, fmt.Errorf("%s: %w", a.Reference, err)
	}
	c.Platform = a.Header.Platform
	c.Orchestration, c.Hooks = a.Contract.Orchestration, a.Contract.Hooks
	c.DescriptorDigest = orchestration.Digest(c.Orchestration, c.Hooks)
	c.Secrets = a.Contract.Secrets
	return c, nil
}

// Declarations decodes and checks the managed materials the image declares. It returns nil for an
// image without secrets.json. An empty secrets.json is still decoded, as it is by secrets sync.
func (c Contract) Declarations() (*materials.Declarations, error) {
	if c.Secrets == nil {
		return nil, nil
	}
	return materials.Decode(c.Secrets)
}

// DirectoryContract reads the contract of an image directory: its schemas/, its flavor's facts, and
// its orchestration.json and hooks.json if they exist.
func DirectoryContract(flavors flavor.Set, dir string) (Contract, error) {
	paths, err := filepath.Glob(filepath.Join(dir, imagecontract.SchemasDir, "*.json"))
	if err != nil {
		return Contract{}, err
	}
	if len(paths) == 0 {
		return Contract{}, fmt.Errorf("%s has no schemas/; build the image with this version of chalkos", dir)
	}
	image, err := imagecontract.Load(dir)
	if err != nil {
		return Contract{}, fmt.Errorf("%s: %w", dir, err)
	}
	c := NewContract(flavors, image)
	for name, to := range map[string]*[]byte{orchestration.File: &c.Orchestration, hook.TableFile: &c.Hooks} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Contract{}, err
		}
		*to = data
	}
	c.DescriptorDigest = orchestration.Digest(c.Orchestration, c.Hooks)
	return c, nil
}
