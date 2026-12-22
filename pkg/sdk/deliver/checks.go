package deliver

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// CheckDeclared is a preflight check of a delivery to a node of c. It refuses an image, described
// by ct, that declares materials missing from the secrets s. It returns a warning for each material
// whose generation parameters changed, as sdkmaterials.CheckDeclared does. image is the image's
// name in messages, from ImageLabel. Without secrets, for example with a client file, nothing is
// checked.
func CheckDeclared(c *Cluster, s *clustersecrets.Secrets, image string, ct sdk.Contract) (warnings []string, err error) {
	if s == nil {
		return nil, nil
	}
	d, err := ct.Declarations()
	if err != nil {
		return nil, fmt.Errorf("the image %s: %w", image, err)
	}
	return sdkmaterials.CheckDeclared(*s, image, d)
}

// Revoked describes a node that presents a node certificate issued before its name's cutoff.
type Revoked struct {
	Issued, Cutoff time.Time
}

// CheckCutoff refuses the node behind conn if the node certificate it presents was issued before
// the cutoff that s has for its name. With ignore the node is not refused but returned as revoked.
// A name without a cutoff passes. So does every node when there are no secrets, for example with a
// client file.
func CheckCutoff(ctx context.Context, conn *client.Conn, s *clustersecrets.Secrets, node string, ignore bool) (*Revoked, error) {
	if s == nil {
		return nil, nil
	}
	cutoff, ok := s.CutoffOf(node)
	if !ok {
		return nil, nil
	}
	if len(conn.PeerCertificates()) == 0 {
		if _, err := conn.Info(ctx, &nodev1.InfoRequest{}); err != nil {
			return nil, flavor.Named(node, err)
		}
	}
	issued := pki.IssuedAt(conn.PeerCertificates()[0])
	if !issued.Before(cutoff) {
		return nil, nil
	}
	if !ignore {
		return nil, fmt.Errorf("%s is revoked: its certificate was issued %s, before the cutoff %s; pass --ignore-revoked to reach it",
			node, issued.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
	}
	return &Revoked{Issued: issued, Cutoff: cutoff}, nil
}

// ImageLabel names an image in the preflight's messages. It is the image's name and, if known, the
// first 12 hex digits of its root hash.
func ImageLabel(name string, rootHash []byte) string {
	if len(rootHash) == 0 {
		return name
	}
	return fmt.Sprintf("%s@%s", name, statusview.ImageName(rootHash, "", ""))
}

// FailedUnitsWarning warns about failed units that would keep a trial's health check from passing,
// leaving out those in ignore. It returns "" if there are none. This is only a warning because the
// node's status also lists units that the boot's check ignores.
func FailedUnitsWarning(failed, ignore []string) string {
	var left []string
	for _, u := range failed {
		if !slices.Contains(ignore, u) {
			left = append(left, u)
		}
	}
	if len(left) == 0 {
		return ""
	}
	return "units failed already: " + strings.Join(left, ", ") + "; the trial rolls back at its deadline unless they recover, the image ignores them or --ignore-unit leaves them out"
}

// FallbackNeeded reports whether the storage section enrolls the fallback keyslot on a volume that
// does not exist yet, or on the volume reset recreates.
func FallbackNeeded(section storage.Section, existing []string, reset string) bool {
	if section.Fallback == storage.FallbackNone {
		return false
	}
	for name, v := range section.Volumes {
		if v.Encryption == storage.EncryptionTPM2 && (name == reset || !slices.Contains(existing, name)) {
			return true
		}
	}
	return false
}

// NodeDeclarations returns the declarations used to cut the node's materials. They come from the
// image that the cluster files give the node, which chalkctl reads itself. reported, the node's own
// contract, only has to agree with them. If it does not, the node runs another image than its
// pool's. If chalkctl cannot read the image, the node gets no materials. When the node reports
// declarations in that case, the call fails, and hint tells the user how to give chalkctl the
// image.
func NodeDeclarations(c *Cluster, node string, reported sdk.Contract, hint string) (*materials.Declarations, error) {
	declared, err := reported.Declarations()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", node, err)
	}
	ct, err := c.ImageContract(node)
	if err != nil {
		if declared == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: chalkctl cuts materials only by the declarations of an image it reads itself, and it cannot read %s's image: %w; give it %s", node, node, err, hint)
	}
	d, err := ct.Declarations()
	if err != nil {
		return nil, fmt.Errorf("%s's image: %w", node, err)
	}
	if !reflect.DeepEqual(d, declared) {
		return nil, fmt.Errorf("%s runs an image whose declarations differ from its pool's image; finish the upgrade first", node)
	}
	return d, nil
}

// RequireSecretsOf refuses secrets that belong to another cluster than c. A cluster without a name,
// as without documents, accepts any secrets.
func RequireSecretsOf(c *Cluster, s clustersecrets.Secrets) error {
	if c == nil || c.Name() == "" {
		return nil
	}
	return s.CheckCluster(c.Name())
}

// RetiredListed refuses a cluster whose cluster files list a retired name. A retired name never
// gets a certificate again, so no command can reach or deliver to such a node.
func RetiredListed(c *Cluster, s clustersecrets.Secrets) error {
	if c.Partial() {
		return nil
	}
	for _, name := range c.NodeNames() {
		if s.IsRetired(name) {
			return fmt.Errorf("%s is retired, but %s; remove it from the cluster files", name, declaredBy(c, name))
		}
	}
	return nil
}

// declaredBy names the document in the cluster files that declares the node, for example
// "MachinePool lab (chalkos.yaml) declares it".
func declaredBy(c *Cluster, name string) string {
	if d := c.Fleet().Declaration(name); d != "" {
		return d + " declares it"
	}
	return "the cluster files declare it"
}
