package chalkctl

import (
	"cmp"
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// imageContract reads the contract of an image directory.
func imageContract(flavors sdkflavor.Set, dir string) (sdk.Contract, error) {
	return sdk.DirectoryContract(flavors, dir)
}

// sameImageFlavor refuses an image from a flag when its flavor differs from the one in the Cluster
// document. The image's flavor is in the metadata.json beside its raw image. flag is the flag as
// given, such as "--pool w=./image". A partial cluster has no flavor to compare.
func (c *cluster) sameImageFlavor(flag string, img *diskImage) error {
	if c.Partial() {
		return nil
	}
	md, err := schema.ReadMetadata(img.dir())
	if err != nil {
		return fmt.Errorf("%s: %w; the image's metadata.json names its flavor", flag, err)
	}
	if md.Flavor == c.Fleet().Spec.Flavor {
		return nil
	}
	return fmt.Errorf("Cluster %s: %s carries the flavor %s, not %s; every image of a cluster carries the cluster's flavor",
		c.name, flag, cmp.Or(md.Flavor, "none"), cmp.Or(c.Fleet().Spec.Flavor, "none"))
}

// warnUnpinned warns about image references in the node's config that have a tag but no digest.
// Every command that checks or delivers config calls it.
func (a *app) warnUnpinned(name string, d sdk.Delivery) {
	for _, w := range d.Unpinned {
		fmt.Fprintf(a.stderr, "chalkctl: warning: %s: %s\n", name, w)
	}
}
