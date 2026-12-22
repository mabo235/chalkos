package rotation_test

import (
	"crypto/x509"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation/rotationtest"
)

// The node issuer's rotation runs without a pause. After the accept phase every node trusts the new
// and the old node issuer. After the refresh it serves a certificate of the new one, and after the
// finish it only trusts the new one. The cluster CAs do not change.
func TestNodeIssuerRotationRunsInOneGo(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	before := store.Secrets()
	var said []string
	sayInto(d, &said)
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	p := stepUntil(t, d, store, c.RotationNodes("a", "b"), req, func(p rotation.Progress) bool {
		if len(p.WaitingFor.Guards) > 0 {
			t.Fatalf("the node issuer's finish waits at %+v", p.WaitingFor.Guards)
		}
		return p.Finished != nil
	})
	if f := p.Finished; f.Target.Name != clustersecrets.TargetNodeIssuer || f.State == "" || f.Advice != "" {
		t.Errorf("finished %+v", f)
	}
	s := store.Secrets()
	if secretstest.NodeIssuer(t, s) == secretstest.NodeIssuer(t, before) || s.CA.Current.CertKey() != before.CA.Current.CertKey() {
		t.Fatal("the node issuer did not change, or the cluster CA did")
	}
	fp := rotationtest.Fingerprint(t, secretstest.NodeIssuer(t, s).Certificate)
	for name, n := range c.Nodes {
		if !n.ServesNodeIssuer(fp) || clusterCAs(n) != 1 || len(n.Cert.NodeIssuers()) != 1 {
			t.Errorf("%s: serves the new node issuer %v, trusts %d cluster CAs", name, n.ServesNodeIssuer(fp), clusterCAs(n))
		}
	}
	for _, want := range []string{
		"  a trusts the 1 cluster CA and the 2 node issuers of the secrets",
		"  no node renews node certificates itself; nothing to deliver",
		"  a serves a certificate of the new node issuer",
		"  b serves a certificate of the new node issuer",
	} {
		if !slices.Contains(said, want) {
			t.Errorf("said %q, want %q", said, want)
		}
	}
}

// A node may already serve a certificate of the new node issuer before the Driver sends it one, for
// example after a restart of the Driver. It is sent nothing, and the Driver says that it already
// serves one.
func TestRefreshLeavesARenewedNodeAlone(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	var said []string
	sayInto(d, &said)
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	nodes := c.RotationNodes("a", "b")
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		return p.Rotation.Phase == clustersecrets.PhaseRefresh && !p.Rotation.Applied
	})
	// a gets its certificate while b is down. Then the Driver restarts.
	setDown(c.Nodes["b"], true)
	if _, err := d.Step(t.Context(), store, nodes, req); err != nil {
		t.Fatal(err)
	}
	setDown(c.Nodes["b"], false)
	c.TakeEvents()
	said = nil
	restarted := &rotation.Driver{Client: "rotation-test"}
	sayInto(restarted, &said)
	if p, err := restarted.Step(t.Context(), store, nodes, req); err != nil || p.Saved != rotation.TransitionApplied {
		t.Fatalf("%+v, %v; want the refresh applied", p, err)
	}
	if events := c.TakeEvents(); !slices.Equal(events, []string{"b node certificate"}) {
		t.Errorf("events %v, want b's certificate alone", events)
	}
	if !slices.Contains(said, "  a serves a certificate of the new node issuer already") {
		t.Errorf("said %q, want a serving one already", said)
	}
}

// A node added during the node issuer's finish still gets a certificate of the new node issuer
// before the rotation ends. The nodes that already serve one are sent nothing.
func TestNodeIssuerFinishRefreshesANodeAddedThen(t *testing.T) {
	c, store, d := newLab(t, "a", "b", "c")
	var said []string
	sayInto(d, &said)
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	stepUntil(t, d, store, c.RotationNodes("a", "b"), req, func(p rotation.Progress) bool {
		return p.Rotation.Phase == clustersecrets.PhaseFinish
	})
	c.TakeEvents()
	stepUntil(t, d, store, c.RotationNodes("a", "b", "c"), req, func(p rotation.Progress) bool { return p.Finished != nil })
	// c must get its certificate before the finish makes every node drop the old node issuer.
	if events := c.TakeEvents(); len(events) == 0 || events[0] != "c node certificate" || slices.Contains(events[1:], "a node certificate") || slices.Contains(events[1:], "b node certificate") {
		t.Errorf("events %v, want c's certificate first and no other", events)
	}
	if fp := rotationtest.Fingerprint(t, secretstest.NodeIssuer(t, store.Secrets()).Certificate); !c.Nodes["c"].ServesNodeIssuer(fp) {
		t.Error("c does not serve a certificate of the new node issuer")
	}
	if !slices.Contains(said, "  c does not serve a certificate of the new node issuer yet; sending it one") {
		t.Errorf("said %q, want c's certificate named", said)
	}
}

// A node joins during the cluster CA's finish. It still serves a certificate of the old node issuer
// and only trusts the old cluster CA, which the secrets no longer accept, so the driver cannot
// reach it. The finish must wait for this node, and the rotation must not end without it.
func TestClusterCAFinishWaitsForANodeAddedThen(t *testing.T) {
	c, store, d := newLab(t, "a", "b", "c")
	req := beginCA
	req.FinishNow = true
	stepUntil(t, d, store, c.RotationNodes("a", "b"), req, func(p rotation.Progress) bool {
		return p.Rotation.Phase == clustersecrets.PhaseFinish
	})
	for range 3 {
		p, err := d.Step(t.Context(), store, c.RotationNodes("a", "b", "c"), req)
		if err != nil {
			t.Fatal(err)
		}
		if p.Rotation.Applied || len(p.WaitingFor.Nodes) != 1 || p.WaitingFor.Nodes[0].Node != "c" {
			t.Fatalf("%+v; want the finish waiting for c", p)
		}
	}
}

// A node holds the node issuer because its image's declarations say so, even if no flavor lists it,
// as with an out-of-tree flavor. The switch delivers the new node issuer to it, and after the
// rotation it holds only that one.
func TestNodeIssuerHolderByDeclarations(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	var said []string
	sayInto(d, &said)
	declared := &materials.Declarations{APIVersion: materials.APIVersion, Shares: []materials.Share{{To: "node.name == 'a'", Key: []string{materials.NodeIssuer}}}}
	nodes := c.RotationNodes("a", "b")
	for i := range nodes {
		nodes[i].Declarations = declared
	}
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
	if !slices.Contains(said, "  a renews node certificates with the new node issuer") || slices.Contains(said, "  "+rotation.NoNodeIssuerHolders) {
		t.Errorf("said %q, want a renewing node certificates with the new node issuer", said)
	}
	want := rotationtest.Fingerprint(t, secretstest.NodeIssuer(t, store.Secrets()).Certificate)
	for name, holds := range map[string]bool{"a": true, "b": false} {
		if got := heldNodeIssuer(t, c.Nodes[name]); (got == want) != holds || !holds && got != "" {
			t.Errorf("%s holds the node issuer %q, want the new one %v", name, got, holds)
		}
	}
}

// A unit granted the material node presents a certificate of the node issuer. The node issuer's
// rotation waits until such a unit has restarted on a node that holds the node issuer.
func TestNodeIssuerRotationWaitsForUnitsGrantedNode(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	declared := &materials.Declarations{
		APIVersion: materials.APIVersion,
		Shares:     []materials.Share{{To: "node.name == 'a'", Key: []string{materials.NodeIssuer}}},
		GrantTo:    map[string][]string{"web.service": {materials.Node}},
	}
	nodes := c.RotationNodes("a", "b")
	for i := range nodes {
		nodes[i].Declarations = declared
	}
	pend(c.Nodes["a"], nil, []string{"web.service"})
	req := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true}
	waited := false
	for range 10 {
		p, err := d.Step(t.Context(), store, nodes, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Begin = false
		if p.Finished != nil {
			t.Fatal("the rotation finished while web.service on a is pending")
		}
		for _, w := range p.WaitingFor.Nodes {
			waited = waited || w.Node == "a" && w.Err != nil && strings.Contains(w.Err.Error(), "web.service")
		}
	}
	if !waited {
		t.Error("the rotation never waited for web.service on a")
	}
	pend(c.Nodes["a"], nil, nil)
	stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
}

// heldNodeIssuer returns the fingerprint of the node issuer in the node's materials, or "" without
// one.
func heldNodeIssuer(t *testing.T, n *rotationtest.Node) string {
	t.Helper()
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if n.Materials == nil {
		return ""
	}
	for _, m := range n.Materials.Materials {
		if m.Name == materials.NodeIssuer {
			return rotationtest.Fingerprint(t, string(m.Current))
		}
	}
	return ""
}

// servedChain returns the certificate chain the node serves, its own certificate first.
func servedChain(t *testing.T, n *rotationtest.Node) []*x509.Certificate {
	t.Helper()
	cert, err := n.Cert.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	var chain []*x509.Certificate
	for _, der := range cert.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, c)
	}
	return chain
}

// verifiesWith returns an error if a client that only trusts the cluster CA ca cannot verify the
// chain.
func verifiesWith(chain []*x509.Certificate, ca string) error {
	roots, err := pki.BundlePool(ca)
	if err != nil {
		return err
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	_, err = chain[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter})
	return err
}

// The finish of the cluster CA's rotation waits at a single Time guard until every client
// certificate of the old CA has expired. That is the longest certificate lifetime after the switch,
// plus the clock skew. Meanwhile each node serves the new CA's cross certificate, so a client that
// only trusts the old CA can still verify it. FinishNow finishes straight away. After that the
// nodes only trust the new CA and serve no cross certificate.
func TestClusterCARotationFinishesOnceOldClientsExpire(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	oldCA, oldCAKey := store.Secrets().CA.Current.Certificate, store.Secrets().CA.Current.CertKey()
	nodes := c.RotationNodes("a", "b")
	p := stepUntil(t, d, store, nodes, beginCA, func(p rotation.Progress) bool {
		return len(p.WaitingFor.Guards) > 0
	})
	s := store.Secrets()
	until := s.Rotation.Switched.Add(s.CutoffLifetime() + pki.ClockSkew)
	if gs := p.WaitingFor.Guards; len(gs) != 1 || s.Rotation.Phase != clustersecrets.PhaseRefresh || !s.Rotation.Applied {
		t.Fatalf("guards %+v in %v; want the applied refresh waiting at one guard", gs, s.Rotation)
	}
	if g := p.WaitingFor.Guards[0]; !g.Target.IsCA() || g.Kind != rotation.GuardTime || g.Name != "clientCertificates" || !g.Overridable ||
		!g.Until.Equal(until) || !strings.Contains(g.Reason, "the finish waits until") {
		t.Fatalf("guard %+v; want clientCertificates until %s", g, until)
	}
	// This is the client certificate that expires last: issued by the old CA at the switch, for the
	// longest lifetime in the secrets, by a host whose clock is ahead by the full tolerated skew.
	// It must still expire before the finish.
	ck, err := pki.IssueClient(oldCAKey, "ahead", pki.RoleReader, s.CutoffLifetime(), s.Rotation.Switched.Add(pki.ClockSkew))
	if err != nil {
		t.Fatal(err)
	}
	if leaf, err := pki.ParseCertificate([]byte(ck.Certificate)); err != nil || leaf.NotAfter.After(until) {
		t.Errorf("a client from a host %v ahead expires at %v, after the finish at %v (%v)", pki.ClockSkew, leaf.NotAfter, until, err)
	}
	if p.RequeueAfter < s.CutoffLifetime()-time.Hour {
		t.Errorf("requeue after %v, want until the guard passes", p.RequeueAfter)
	}
	for name, n := range c.Nodes {
		chain := servedChain(t, n)
		if len(chain) != 3 {
			t.Errorf("%s serves %d certificates, want its chain and the cross certificate", name, len(chain))
		}
		for ca, pem := range map[string]string{"old": oldCA, "new": s.CA.Current.Certificate} {
			if err := verifiesWith(chain, pem); err != nil {
				t.Errorf("%s: a client of the %s cluster CA alone: %v", name, ca, err)
			}
		}
	}
	if p, err := d.Step(t.Context(), store, nodes, beginCA); err != nil || p.Saved != rotation.TransitionNone || len(p.WaitingFor.Guards) != 1 {
		t.Fatalf("a Step before the guard passes: %+v, %v", p, err)
	}

	req := beginCA
	req.FinishNow = true
	var passed []rotation.Guard
	p = stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool {
		passed = append(passed, p.Passed...)
		return p.Finished != nil
	})
	if len(passed) != 1 || passed[0].Name != "clientCertificates" {
		t.Errorf("FinishNow passed %+v, want clientCertificates", passed)
	}
	if f := p.Finished; !f.Target.IsCA() || f.Advice == "" {
		t.Errorf("finished %+v, want advice on client files", f)
	}
	for name, n := range c.Nodes {
		chain := servedChain(t, n)
		if clusterCAs(n) != 1 || len(chain) != 2 {
			t.Errorf("%s trusts %d cluster CAs and serves %d certificates, want the new CA alone and no cross certificate", name, clusterCAs(n), len(chain))
		}
		if err := verifiesWith(chain, oldCA); err == nil {
			t.Errorf("%s still verifies for a client of the old cluster CA alone", name)
		}
	}
}
