package clustersecrets

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// The targets of a rotation that are not materials: the cluster CA and the node issuer.
const (
	TargetCA         = "ca"
	TargetNodeIssuer = "node-issuer"
)

// Target is the target of a rotation: a cluster's CA, its node issuer, or a material or group of
// materials that its images declare.
type Target struct {
	Cluster, Name string
}

// IsCA and IsNodeIssuer report whether t is a core target.
func (t Target) IsCA() bool         { return t.Name == TargetCA }
func (t Target) IsNodeIssuer() bool { return t.Name == TargetNodeIssuer }

// String returns the target as an argument of chalkctl rotate: <cluster>/<name>.
func (t Target) String() string { return t.Cluster + "/" + t.Name }

// ParseTarget parses an argument of chalkctl rotate: <cluster>/<name>, or only <name> if there is a
// single cluster. clusters has the names from the cluster files, in name order.
func ParseTarget(arg string, clusters []string) (Target, error) {
	if arg == "os-ca" || strings.HasSuffix(arg, "/os-ca") {
		return Target{}, errors.New("os-ca is gone: each cluster has its own CA; rotate <cluster>/ca")
	}
	cluster, name, prefixed := strings.Cut(arg, "/")
	if arg == "" {
		return Target{}, errors.New("no target; name one as <cluster>/ca, <cluster>/node-issuer or <cluster>/<material or group>")
	}
	if !prefixed {
		name = arg
		switch len(clusters) {
		case 1:
			return Target{Cluster: clusters[0], Name: name}, nil
		case 0:
			return Target{}, fmt.Errorf("the documents have no cluster to rotate %s of", name)
		}
		return Target{}, fmt.Errorf("the documents have the clusters %s; name the target as <cluster>/%s", strs.And(clusters), name)
	}
	switch {
	case cluster == "" || name == "" || strings.Contains(name, "/"):
		return Target{}, fmt.Errorf("%q is no target; name one as <cluster>/ca, <cluster>/node-issuer or <cluster>/<material or group>", arg)
	case !slices.Contains(clusters, cluster):
		return Target{}, fmt.Errorf("no cluster %s in the documents (they have: %s)", cluster, strings.Join(clusters, ", "))
	}
	return Target{Cluster: cluster, Name: name}, nil
}

// Materials returns the materials that t rotates, in name order: the material with its name, or
// every material in the group with its name. It is empty for the cluster CA and the node issuer. d
// has the declarations of the cluster's images.
//
// A group's materials rotate together, so a material in a group is refused with an error that names
// the group. A leaf is refused with an error that names the material that issues it.
func (t Target) Materials(d *materials.Declarations) ([]string, error) {
	if t.IsCA() || t.IsNodeIssuer() {
		return nil, nil
	}
	if t.Name == "" {
		return nil, fmt.Errorf("no target of cluster %s named", t.Cluster)
	}
	if d == nil || len(d.Materials) == 0 {
		return nil, fmt.Errorf("the images of cluster %s declare no materials, so it has no %s to rotate", t.Cluster, t.Name)
	}
	if m, ok := d.Materials[t.Name]; ok {
		if m.Group != "" {
			return nil, fmt.Errorf("%s rotates with its group %s; rotate %s", t.Name, m.Group, Target{t.Cluster, m.Group})
		}
		return []string{t.Name}, nil
	}
	if leaf, ok := d.Leaves[t.Name]; ok {
		from := leaf.From
		if g := d.Materials[from].Group; g != "" {
			return nil, fmt.Errorf("%s is a leaf, issued per node; rotate %s, the group of %s, which issues it", t.Name, g, from)
		}
		return nil, fmt.Errorf("%s is a leaf, issued per node; rotate %s, which issues it", t.Name, from)
	}
	var names []string
	for _, name := range slices.Sorted(maps.Keys(d.Materials)) {
		if d.Materials[name].Group == t.Name {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("cluster %s declares no material or group %s (it has: %s)", t.Cluster, t.Name, strings.Join(Targets(d), ", "))
	}
	return names, nil
}

// Targets returns what a cluster with the declarations d can rotate besides its CA and node issuer:
// its groups, and the materials without a group, in name order.
func Targets(d *materials.Declarations) []string {
	if d == nil {
		return nil
	}
	seen := map[string]bool{}
	for name, m := range d.Materials {
		if m.Group != "" {
			name = m.Group
		}
		seen[name] = true
	}
	return slices.Sorted(maps.Keys(seen))
}
