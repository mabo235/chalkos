package materials

import (
	"maps"
	"slices"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// For returns the materials of one node of the cluster that s belongs to. It works out the node's
// role and static addresses from docs, then calls Cut. The role comes from the first flavor in
// flavors that declares roles, otherwise from the roles in the image's descriptor. Without either,
// the node has no role. For returns nil without an error for an image that declares nothing.
func For(flavors sdkflavor.Set, descriptor *orchestration.Compiled, s clustersecrets.Secrets, d *materials.Declarations, node string, docs []config.Document, now time.Time) (*nodev1.Materials, error) {
	if d == nil {
		return nil, nil
	}
	n := Node{Name: node, Addresses: config.StaticAddresses(docs)}
	if roles := sdkflavor.Hooks[sdkflavor.Roles](flavors); len(roles) > 0 {
		var err error
		if n.Role, err = roles[0].DeclaredRole(oneNode{cluster: s.Cluster, node: node, docs: docs}, node); err != nil {
			return nil, err
		}
	} else if descriptor != nil {
		n.Role = DescriptorRole(descriptor, node, docs)
	}
	return Cut(s, d, n, now)
}

// DescriptorRole returns the role that the descriptor declares for a node with these documents,
// with the descriptor's flags at their defaults. Coordinator is set when one of the roles is
// "coordinator".
func DescriptorRole(descriptor *orchestration.Compiled, node string, docs []config.Document) sdkflavor.Role {
	declared := descriptor.DeclaredRoles(orchestration.DeclaredNode(descriptor.Bundle.Descriptor.Flavor, node, docs))
	var r sdkflavor.Role
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		if declared[name] == true {
			r.Names = append(r.Names, name)
			r.Coordinator = r.Coordinator || name == "coordinator"
		}
	}
	return r
}

// oneNode is a cluster that contains only the node itself, built from its own documents.
type oneNode struct {
	cluster, node string
	docs          []config.Document
}

func (o oneNode) Name() string                                { return o.cluster }
func (o oneNode) Partial() bool                               { return false }
func (o oneNode) NodeNames() []string                         { return []string{o.node} }
func (o oneNode) Documents(string) ([]config.Document, error) { return o.docs, nil }

// Held reports whether the materials in the node's status match the cut. The cluster, the set of
// names and the digest of every material must match. Leaves are issued anew for each cut, so their
// digests never match and only their presence counts. A node without materials matches a cut
// without materials.
func Held(st *nodev1.MaterialsStatus, cut *nodev1.Materials) bool {
	if cut == nil {
		return true
	}
	if st == nil {
		return len(cut.GetMaterials()) == 0
	}
	if st.GetCluster() != cut.GetCluster() {
		return false
	}
	held := map[string]string{}
	for _, m := range st.GetMaterials() {
		held[m.GetName()] = m.GetDigest()
	}
	if len(held) != len(cut.GetMaterials()) {
		return false
	}
	for _, m := range cut.GetMaterials() {
		digest, ok := held[m.GetName()]
		if !ok || (m.GetType() != string(materials.Leaf) && digest != materials.Digest(m)) {
			return false
		}
	}
	return true
}

// Current reports whether the node has the materials of the cut (see Held) and none of its leaves
// is due for renewal at now. A delivery can then skip them. The declarations d give each leaf's
// renewBefore.
func Current(st *nodev1.MaterialsStatus, cut *nodev1.Materials, d *materials.Declarations, now time.Time) bool {
	if !Held(st, cut) {
		return false
	}
	held := map[string]*nodev1.MaterialDigest{}
	for _, m := range st.GetMaterials() {
		held[m.GetName()] = m
	}
	for _, m := range cut.GetMaterials() {
		if m.GetType() == string(materials.Leaf) && leafDue(held[m.GetName()], m, d, now) {
			return false
		}
	}
	return true
}

// leafDue reports whether the leaf on the node is due for renewal at now, according to
// LeafSpec.RenewAt. A leaf is not due when a new one would expire no later, as happens under a CA
// that caps the expiry.
func leafDue(held *nodev1.MaterialDigest, issued *nodev1.Material, d *materials.Declarations, now time.Time) bool {
	var spec materials.LeafSpec
	if d != nil {
		spec = d.Leaves[held.GetName()]
	}
	notAfter := held.GetNotAfter().AsTime()
	if now.Before(spec.RenewAt(held.GetNotBefore().AsTime(), notAfter)) {
		return false
	}
	e, err := materials.Describe(issued)
	return err != nil || e.NotAfter == nil || e.NotAfter.After(notAfter)
}
