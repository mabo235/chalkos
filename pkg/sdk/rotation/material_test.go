package rotation_test

import (
	"bytes"
	"crypto/x509"
	"slices"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation/rotationtest"
)

// tokenDeclarations declares a random clusterToken that every node gets with its key.
func tokenDeclarations() *materials.Declarations {
	return &materials.Declarations{
		APIVersion: materials.APIVersion,
		Materials:  map[string]materials.Material{"clusterToken": {Type: materials.Random, Bytes: 32}},
		Shares:     []materials.Share{{To: "true", Key: []string{"clusterToken"}}},
		GrantTo:    map[string][]string{"db.service": {"clusterToken"}},
	}
}

// tokenSecrets returns the secrets of cluster db-a, whose images declare tokenDeclarations.
func tokenSecrets(t *testing.T) clustersecrets.Secrets {
	t.Helper()
	s, err := clustersecrets.Generate("db-a", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(tokenDeclarations(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return s
}

// newTokenCluster serves the nodes of cluster db-a, whose images declare tokenDeclarations.
func newTokenCluster(t *testing.T, names ...string) (*rotationtest.Cluster, *rotationtest.Store, *rotation.Driver, []rotation.Node) {
	t.Helper()
	s := tokenSecrets(t)
	var specs []rotationtest.Spec
	for _, name := range names {
		specs = append(specs, rotationtest.Spec{Name: name})
	}
	c := rotationtest.New(t, s, specs)
	nodes := c.RotationNodes(names...)
	for i := range nodes {
		nodes[i].Declarations = tokenDeclarations()
	}
	return c, rotationtest.NewStore(t, s), &rotation.Driver{Client: "rotation-test"}, nodes
}

// delivered returns the clusterToken on the node: its current value and the number of accepted
// values.
func delivered(t *testing.T, n *rotationtest.Node) ([]byte, int) {
	t.Helper()
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if n.Materials == nil {
		return nil, 0
	}
	for _, m := range n.Materials.Materials {
		if m.Name == "clusterToken" {
			return m.Current, len(m.Accepted)
		}
	}
	return nil, 0
}

// A material without a declared rotation rotates generically and without a pause. Accept delivers
// the new value as accepted, switch makes it current, refresh delivers again, and finish drops the
// old value.
func TestStepRotatesAMaterialGenerically(t *testing.T) {
	c, store, d, nodes := newTokenCluster(t, "v1", "v2")
	old := store.Secrets().Materials["clusterToken"].Current.Value
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "clusterToken"}, Declarations: tokenDeclarations(), Begin: true}
	var next []byte
	p := stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		if len(p.WaitingFor.Guards) > 0 {
			t.Fatalf("the generic rotation waits at %+v", p.WaitingFor)
		}
		s := store.Secrets()
		if r := s.Rotation; r != nil && r.Phase == clustersecrets.PhaseAccept && r.Applied {
			next = s.Materials["clusterToken"].Next.Value
			for _, n := range c.Nodes {
				if current, accepted := delivered(t, n); !bytes.Equal(current, old) || accepted != 1 {
					t.Errorf("%s holds the old value %v and %d accepted after the accept", n.Name, bytes.Equal(current, old), accepted)
				}
			}
		}
		return p.Finished != nil
	})
	if f := p.Finished; f.Target.Name != "clusterToken" || f.State != "every holder has the new value only" {
		t.Errorf("finished %+v", f)
	}
	s := store.Secrets()
	if s.Rotation != nil || !bytes.Equal(s.Materials["clusterToken"].Current.Value, next) || next == nil {
		t.Fatal("the rotation did not make the next value current")
	}
	for _, n := range c.Nodes {
		if current, accepted := delivered(t, n); !bytes.Equal(current, next) || accepted != 0 {
			t.Errorf("%s holds the new value %v and %d accepted after the finish", n.Name, bytes.Equal(current, next), accepted)
		}
	}
}

// holdingFlavor is a flavor that reports the nodes in holders as holders of the node issuer.
type holdingFlavor struct {
	holders []string
}

func (holdingFlavor) Name() string                                { return "holding" }
func (f holdingFlavor) NodeIssuerHolders(flavor.Cluster) []string { return f.holders }

// Every Step checks the holders of the node issuer. The phase stops at a holder whose image cannot
// receive the node issuer, even if that node joined after the begin.
func TestHoldersCheckedEveryStep(t *testing.T) {
	c, store, d := newLab(t, "cp1", "cp2", "cp3")
	holders := &holdingFlavor{}
	d.Flavors = flavor.Set{holders}
	// These declarations give the node issuer with its key to every node.
	holding := &materials.Declarations{APIVersion: materials.APIVersion, Shares: []materials.Share{{To: "true", Key: []string{materials.NodeIssuer}}}}
	nodes := c.RotationNodes("cp1", "cp2")
	for i := range nodes {
		nodes[i].Declarations = holding
	}
	holders.holders = []string{"cp1", "cp2"}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	if _, err := d.Step(t.Context(), store, nodes, req); err != nil {
		t.Fatal(err)
	}
	// cp3 runs an image whose declarations do not give it the node issuer.
	d.Flavors = flavor.Set{holdingFlavor{holders: []string{"cp1", "cp2", "cp3"}}}
	withoutNodeIssuer := &materials.Declarations{APIVersion: materials.APIVersion}
	more := append(nodes, rotation.Node{Name: "cp3", Address: c.Addrs["cp3"], Declarations: withoutNodeIssuer})
	_, err := d.Step(t.Context(), store, more, req)
	if err == nil || !strings.Contains(err.Error(), "cp3 holds the node issuer, but the materials its image declares give it no nodeIssuer") {
		t.Errorf("a Step with a holder that cannot hold the node issuer: %v", err)
	}
}

// The cluster CA's rotation runs on every node of the cluster. At the end each node only trusts the
// new CA, and serves a certificate of the node issuer that the new CA signed anew.
func TestClusterCARotation(t *testing.T) {
	s := secretstest.Cluster(t, "lab", time.Now())
	c := rotationtest.New(t, s, []rotationtest.Spec{{Name: "cp1"}, {Name: "w1"}})
	store := rotationtest.NewStore(t, s)
	d := &rotation.Driver{Client: "rotation-test"}
	nodes := c.RotationNodes("cp1", "w1")
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetCA}, Begin: true, FinishNow: true}
	p := stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
	if !p.Finished.Target.IsCA() {
		t.Errorf("finished %+v", p.Finished)
	}
	after := store.Secrets()
	if after.CA.Current.Certificate == s.CA.Current.Certificate || after.NodeIssuer.Current.Key != s.NodeIssuer.Current.Key {
		t.Error("the rotation did not replace the cluster CA, or replaced the node issuer's key")
	}
	for _, name := range []string{"cp1", "w1"} {
		n := c.Nodes[name]
		if !n.ServesNodeIssuer(rotationtest.Fingerprint(t, after.NodeIssuer.Current.Certificate)) {
			t.Errorf("%s does not serve a certificate of the re-signed node issuer", name)
		}
		if got := n.Cert.NodeIssuers(); len(got) != 1 {
			t.Errorf("%s trusts %d node issuers", name, len(got))
		}
	}
}

// If the images stop declaring a material during its rotation, the rotation continues generically
// with the materials in its record.
func TestStepContinuesARotationOfADroppedMaterial(t *testing.T) {
	_, store, d, nodes := newTokenCluster(t, "v1")
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "clusterToken"}, Declarations: tokenDeclarations(), Begin: true}
	if _, err := d.Step(t.Context(), store, nodes, req); err != nil {
		t.Fatal(err)
	}
	req.Begin, req.Declarations = false, &materials.Declarations{APIVersion: materials.APIVersion}
	p := stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
	if p.Finished.Target.Name != "clusterToken" || store.Secrets().Rotation != nil {
		t.Errorf("finished %+v", p.Finished)
	}
}

// pend sets the units that the node reports as pending, and those in stuck that stay pending after
// a delivery.
func pend(n *rotationtest.Node, pending, stuck []string) {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	n.Pending, n.Stuck = pending, stuck
}

// A phase is not applied while a node's granted units still run with old materials. The driver
// delivers again, which restarts the units, then waits and lists the units that stay pending. It
// moves on once they have restarted. The node holds the right materials the whole time.
func TestStepWaitsForPendingUnits(t *testing.T) {
	c, store, d, nodes := newTokenCluster(t, "v1", "v2")
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "clusterToken"}, Declarations: tokenDeclarations(), Begin: true}
	pend(c.Nodes["v1"], nil, []string{"db.service"})
	for range 5 {
		p, err := d.Step(t.Context(), store, nodes, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Begin = false
		if r := p.Rotation; r == nil || r.Phase != clustersecrets.PhaseAccept || r.Applied {
			t.Fatalf("the rotation moved on to %+v while db.service on v1 is pending", r)
		}
	}
	p, err := d.Step(t.Context(), store, nodes, req)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.WaitingFor.Nodes; len(w) != 1 || w[0].Node != "v1" || w[0].Failed || !strings.Contains(w[0].Err.Error(), "db.service") || !strings.Contains(w[0].Err.Error(), "chalkctl logs v1 --unit=db.service, see chalkctl status v1") || strings.Contains(w[0].Err.Error(), "systemctl") {
		t.Fatalf("waiting for %+v, want v1 with db.service named", w)
	}
	// db.service starts after another restart. A new Driver, as in a resumed run, delivers again
	// although v1 already holds its materials.
	pend(c.Nodes["v1"], []string{"db.service"}, nil)
	d = &rotation.Driver{Client: "rotation-test"}
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		return p.Rotation != nil && p.Rotation.Phase == clustersecrets.PhaseSwitch
	})
	if n := c.Nodes["v1"]; len(n.Pending) != 0 {
		t.Errorf("v1 reports %v pending, want them restarted by another delivery", n.Pending)
	}
}

// A pending unit does not hold up a rotation if it is granted neither the rotated material nor a
// leaf issued from it.
func TestStepPassesUnitsOfOtherMaterials(t *testing.T) {
	c, store, d, nodes := newTokenCluster(t, "v1", "v2")
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "clusterToken"}, Declarations: tokenDeclarations(), Begin: true}
	pend(c.Nodes["v1"], nil, []string{"backup.service"})
	if _, err := d.Step(t.Context(), store, nodes, req); err != nil {
		t.Fatal(err)
	}
	req.Begin = false
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		return p.Rotation != nil && p.Rotation.Phase == clustersecrets.PhaseSwitch
	})
}

// With nil units, UnitsRestarted waits for every pending unit. With an empty list it waits for
// none.
func TestUnitsRestartedWithoutUnits(t *testing.T) {
	st := &nodev1.StatusResponse{Materials: &nodev1.MaterialsStatus{PendingUnits: []string{"backup.service"}}}
	if err := rotation.UnitsRestarted("v1", st, nil); err == nil || !strings.Contains(err.Error(), "backup.service") {
		t.Errorf("UnitsRestarted without units = %v, want backup.service pending", err)
	}
	if err := rotation.UnitsRestarted("v1", st, []string{}); err != nil {
		t.Errorf("UnitsRestarted with no units = %v, want none pending", err)
	}
}

// UnitsGranted returns the units that are granted one of the materials or a leaf issued from one.
func TestUnitsGranted(t *testing.T) {
	d := &materials.Declarations{
		Leaves:  map[string]materials.LeafSpec{"client": {From: "ca"}},
		GrantTo: map[string][]string{"a.service": {"client"}, "b.service": {"ca"}, "c.service": {"clusterToken", materials.Node}},
	}
	if got := d.UnitsGranted([]string{"ca"}); !slices.Equal(got, []string{"a.service", "b.service"}) {
		t.Errorf("UnitsGranted(ca) = %v", got)
	}
	if got := d.UnitsGranted([]string{"clusterToken"}); !slices.Equal(got, []string{"c.service"}) {
		t.Errorf("UnitsGranted(clusterToken) = %v", got)
	}
}

// UnitsRestarted fails for a node that could not read the state of its granted units. Its status
// then has an error for the materials section and no list of pending units.
func TestUnitsRestartedRefusesAnUnreadMaterialsSection(t *testing.T) {
	st := &nodev1.StatusResponse{Errors: []*nodev1.SectionError{{Section: "materials", Message: "read which granted units run with their files: systemctl did not answer"}}}
	err := rotation.UnitsRestarted("v1", st, []string{"db.service"})
	if err == nil || !strings.Contains(err.Error(), "systemctl did not answer") {
		t.Errorf("err = %v, want the materials section's error", err)
	}
	if err := rotation.UnitsRestarted("v1", &nodev1.StatusResponse{}, []string{"db.service"}); err != nil {
		t.Errorf("a node without materials: %v", err)
	}
}

// A CA made before crossSign was set cannot sign a cross certificate. Beginning the rotation of its
// group then gives a warning. That rotation makes a CA that can, so the next one cross-signs
// without a warning.
func TestStepWarnsOfACAItCannotCrossSign(t *testing.T) {
	c, store, d := newLab(t, "a")
	decl := secretstest.Declarations()
	ca := decl.Materials["ca"]
	ca.CrossSign = true
	decl.Materials["ca"] = ca
	nodes := c.RotationNodes("a")
	for i := range nodes {
		nodes[i].Declarations = decl
	}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: "cas"}, Declarations: decl, Begin: true}
	p, err := d.Step(t.Context(), store, nodes, req)
	if err != nil || p.Saved != rotation.TransitionBegin {
		t.Fatalf("begin: %v, saved %v", err, p.Saved)
	}
	want := "materials.ca asks to be cross-signed, and its current CA cannot sign one (made before crossSign was set): clients that trust it alone lose servers of the new CA from the switch until they are refreshed; the next rotation cross-signs"
	if !slices.Contains(p.Warnings, want) || len(p.Warnings) != 1 {
		t.Fatalf("warnings %q", p.Warnings)
	}
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
	p, err = d.Step(t.Context(), store, nodes, req)
	if err != nil || p.Saved != rotation.TransitionBegin {
		t.Fatalf("the next begin: %v, saved %v", err, p.Saved)
	}
	if len(p.Warnings) != 0 || store.Secrets().CrossSignedOf("ca") == "" {
		t.Fatalf("the next rotation: warnings %q, cross-signed %t", p.Warnings, store.Secrets().CrossSignedOf("ca") != "")
	}
}

// A leaf that is due for renewal does not hold up the rotation of another material. Deliveries
// renew leaves, and a rotation only checks the materials it rotates.
func TestStepPassesADueLeaf(t *testing.T) {
	decl := tokenDeclarations()
	decl.Materials["peerCA"] = materials.Material{Type: materials.X509CA, Subject: &materials.Subject{CommonName: "peers"}, Algorithm: "ecdsa-p256", Lifetime: "10y"}
	decl.Leaves = map[string]materials.LeafSpec{"peer": {From: "peerCA", Subject: materials.Subject{CommonName: "node.name"}, Usages: []string{"client"}, Lifetime: "1y", RenewBefore: "300d"}}
	decl.Shares = append(decl.Shares, materials.Share{To: "true", Leaves: []string{"peer"}})
	s, err := clustersecrets.Generate("db-a", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(decl, time.Now()); err != nil {
		t.Fatal(err)
	}
	c := rotationtest.New(t, s, []rotationtest.Spec{{Name: "v1"}, {Name: "v2"}})
	nodes := c.RotationNodes("v1", "v2")
	for i := range nodes {
		nodes[i].Declarations = decl
	}
	// This leaf has 100 days left, which is within its renewBefore of 300 days.
	due, err := pki.IssueLeaf(s.Materials["peerCA"].Current.CertKey(), pki.Leaf{CommonName: "peer", Client: true, Validity: 100 * 24 * time.Hour}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store, d := rotationtest.NewStore(t, s), &rotation.Driver{Client: "rotation-test"}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "clusterToken"}, Declarations: decl, Begin: true}
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		// Give each node a due leaf before the next Step, whatever the last delivery sent.
		for _, n := range c.Nodes {
			n.Mu.Lock()
			for _, m := range n.Materials.GetMaterials() {
				if m.Name == "peer" {
					m.Leaf = []byte(due.Certificate + due.Key)
				}
			}
			n.Mu.Unlock()
		}
		return p.Finished != nil
	})
}

// A node may hold only a leaf of a rotating CA. The refresh gives it one of the new CA, so that it
// still has a valid leaf after the finish. A node that also holds the CA got its new leaf at the
// switch, and the refresh sends it nothing.
func TestStepRenewsLeavesOfARotatedCA(t *testing.T) {
	decl := &materials.Declarations{
		APIVersion: materials.APIVersion,
		Materials:  map[string]materials.Material{"storeCA": {Type: materials.X509CA, Subject: &materials.Subject{CommonName: "store"}, Algorithm: "ecdsa-p256", Lifetime: "10y"}},
		Leaves:     map[string]materials.LeafSpec{"storeClient": {From: "storeCA", Subject: materials.Subject{CommonName: "node.name"}, Usages: []string{"client"}, Lifetime: "1y"}},
		Shares: []materials.Share{
			{To: "node.name == 'server'", Key: []string{"storeCA"}},
			{To: "node.name == 'both'", Trust: []string{"storeCA"}, Leaves: []string{"storeClient"}},
			{To: "node.name == 'worker'", Leaves: []string{"storeClient"}},
		},
	}
	now := time.Now()
	s, err := clustersecrets.Generate("db-a", "", now.Add(-48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(decl, now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	names := []string{"server", "both", "worker"}
	c := rotationtest.New(t, s, []rotationtest.Spec{{Name: "server"}, {Name: "both"}, {Name: "worker"}})
	nodes := c.RotationNodes(names...)
	for i := range nodes {
		nodes[i].Declarations = decl
		if c.Nodes[names[i]].Materials, err = sdkmaterials.Cut(s, decl, sdkmaterials.Node{Name: names[i]}, now.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	leaf := func(name string) string {
		n := c.Nodes[name]
		n.Mu.Lock()
		defer n.Mu.Unlock()
		for _, m := range n.Materials.GetMaterials() {
			if m.Name == "storeClient" {
				return string(m.Leaf)
			}
		}
		t.Fatalf("%s holds no storeClient", name)
		return ""
	}
	old := leaf("worker")
	store, d := rotationtest.NewStore(t, s), &rotation.Driver{Client: "rotation-test"}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "db-a", Name: "storeCA"}, Declarations: decl, Begin: true}
	var switched, refreshed string
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		switch r := p.Rotation; {
		case r == nil || !r.Applied:
		case r.Phase == clustersecrets.PhaseSwitch:
			switched = leaf("both")
			if leaf("worker") != old {
				t.Error("worker got a leaf before the refresh")
			}
		case r.Phase == clustersecrets.PhaseRefresh:
			refreshed = leaf("worker")
			if leaf("both") != switched {
				t.Error("the refresh sent both another leaf")
			}
		}
		return p.Finished != nil
	})
	if refreshed == old || leaf("worker") != refreshed {
		t.Error("worker did not get its leaf once, in the refresh")
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(store.Secrets().Materials["storeCA"].Current.Certificate))
	for _, name := range []string{"both", "worker"} {
		cert, err := pki.FirstCertificate([]byte(leaf(name)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Errorf("the leaf of %s after the rotation: %v", name, err)
		}
	}
}
