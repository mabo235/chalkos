package deliver

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Unread is an image whose declarations were not read. If Err is nil, the image is not built yet.
// Otherwise Err says why it could not be read from its registry.
type Unread struct {
	Cluster, Image string
	Err            error
}

// ClusterDeclarations returns the materials that the images of fc's pools declare. All of them must
// declare the same. chalkctl secrets sync and the chalkos controller generate a cluster's materials
// from them.
//
// If an image is not built yet, declarations is nil and unread names the image. With lenient, the
// same applies to an image that cannot be read. For a cluster without pools, both are nil.
func ClusterDeclarations(fc *fleet.Cluster, lenient bool) (declarations *materials.Declarations, unread *Unread, err error) {
	type declared struct {
		pool, image, digest string
		// canonical is the re-encoded form of the declarations, used to compare them.
		canonical []byte
		d         *materials.Declarations
	}
	var seen []declared
	for _, p := range slices.SortedFunc(slices.Values(fc.Pools), func(a, b *fleet.Pool) int { return strings.Compare(a.Name, b.Name) }) {
		architectures := p.Architectures()
		for _, architecture := range architectures {
			d, flavor, built, err := imageSecrets(fc, p.Spec.ImageName, architecture)
			if err != nil && lenient {
				return nil, &Unread{Cluster: fc.Name(), Image: p.Spec.ImageName, Err: err}, nil
			}
			if err != nil {
				return nil, nil, fmt.Errorf("MachinePool %s: the image %s: %w", p.Name, p.Spec.ImageName, err)
			}
			if !built {
				return nil, &Unread{Cluster: fc.Name(), Image: p.Spec.ImageName}, nil
			}
			// The declarations belong to the flavor, so the image must have the cluster's flavor.
			if flavor != fc.Spec.Flavor {
				return nil, nil, fmt.Errorf("Cluster %s: the image %s of MachinePool %s carries the flavor %s, not %s; every image of a cluster carries the cluster's flavor",
					fc.Name(), p.Spec.ImageName, p.Name, cmp.Or(flavor, "none"), cmp.Or(fc.Spec.Flavor, "none"))
			}
			if d == nil && flavor != "" {
				return nil, nil, fmt.Errorf("Cluster %s: the image %s of MachinePool %s carries no secrets.json, which every image of a flavor carries; build it with this version of chalkos",
					fc.Name(), p.Spec.ImageName, p.Name)
			}
			// Only an unflavored image without secrets.json declares nothing. An existing file is
			// decoded even if it is empty.
			decoded := &materials.Declarations{APIVersion: materials.APIVersion, Flavor: fc.Spec.Flavor}
			if d != nil {
				if decoded, err = materials.Decode(d); err != nil {
					return nil, nil, fmt.Errorf("Cluster %s: the image %s: %w", fc.Name(), p.Spec.ImageName, err)
				}
			}
			canonical, err := json.Marshal(decoded)
			if err != nil {
				return nil, nil, err
			}
			sum := sha256.Sum256(d)
			image := p.Spec.ImageName
			if len(architectures) > 1 {
				image += " (" + architecture + ")"
			}
			seen = append(seen, declared{p.Name, image, "sha256:" + hex.EncodeToString(sum[:])[:12], canonical, decoded})
		}
	}
	if len(seen) == 0 {
		return nil, nil, nil
	}
	if slices.ContainsFunc(seen, func(d declared) bool { return !bytes.Equal(d.canonical, seen[0].canonical) }) {
		var list []string
		for _, d := range seen {
			list = append(list, fmt.Sprintf("%s %s %s", d.pool, d.image, d.digest))
		}
		return nil, nil, fmt.Errorf("Cluster %s: the images of its pools declare different materials: %s; every image of a cluster declares the same materials", fc.Name(), strings.Join(list, ", "))
	}
	return seen[0].d, nil, nil
}

// imageSecrets reads the secrets.json of the cluster's image for the architecture, and the flavor in
// its metadata.json. It reads them from the image's directory or from the contract of its OCI
// artifact. built is false if the directory does not exist yet. data is nil if the image has no
// secrets.json.
func imageSecrets(fc *fleet.Cluster, name, architecture string) (data []byte, flavor string, built bool, err error) {
	img, err := fc.Image(name)
	if err != nil {
		return nil, "", false, err
	}
	if dir := img.Source.Directory; dir != "" {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			return nil, "", false, nil
		}
		md, err := schema.ReadMetadata(dir)
		if err != nil {
			return nil, "", false, err
		}
		data, err := os.ReadFile(filepath.Join(dir, materials.File))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, md.Flavor, true, nil
		}
		return data, md.Flavor, err == nil, err
	}
	a, err := fc.ArtifactFor(img.Source.OCI, architecture)
	if err != nil {
		return nil, "", false, err
	}
	md, err := schema.ParseMetadata(a.Contract.Metadata)
	if err != nil {
		return nil, "", false, err
	}
	return a.Contract.Secrets, md.Flavor, true, nil
}
