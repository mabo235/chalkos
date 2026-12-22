package chalkd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// adminOf issues an admin client certificate signed by the cluster CA.
func adminOf(t *testing.T, clusterCA pki.CertKey) (*tls.Certificate, *x509.Certificate) {
	t.Helper()
	ck, err := pki.IssueClient(clusterCA, "chalkctl", pki.RoleAdmin, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	return &pair, leaf
}

// withClusterCAs returns the node's trust bundle with its cluster CAs replaced by those in the PEM
// bundle.
func withClusterCAs(s *Server, bundle string) *nodev1.TrustBundle {
	t := s.Certificate.Trust()
	t.ClusterCa = []byte(bundle)
	return t
}

// asCaller returns the context of a call with the client certificate cert.
func asCaller(cert *x509.Certificate) context.Context {
	return rpc.WithPeer(context.Background(), cert)
}

// TestApplyConfigReplacesTheClusterCAs checks that a node trusts delivered cluster CAs at once,
// without a restart. It refuses cluster CAs that would lock out the node or the caller.
func TestApplyConfigReplacesTheClusterCAs(t *testing.T) {
	s, r := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	clusterCA, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	next, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, admin := adminOf(t, clusterCA)
	nextClient, nextAdmin := adminOf(t, next)
	both := pki.Bundle(clusterCA.Certificate, next.Certificate)
	leaf, _ := pki.IssueLeaf(next, pki.Leaf{CommonName: "leaf", Client: true}, time.Now())
	renewed, _ := pki.IssueNode(testNodeIssuer(t), pki.NodeNames{CommonName: "n1", DNSNames: []string{"n1"}}, time.Now())

	addr := serveTLS(t, s.Handler(), TLSConfig(s.Certificate.GetCertificate, s.Certificate.ClientCAs))
	roots, _ := pki.BundlePool(both)
	reach := func() error {
		c, err := client.Dial(addr, client.Options{Verify: client.ByCA(roots, "n1"), Certificate: nextClient})
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Info(context.Background(), &nodev1.InfoRequest{})
		return err
	}
	if err := reach(); err == nil {
		t.Fatal("a client of a cluster CA the node does not trust reached it")
	}

	for name, tc := range map[string]struct {
		caller *x509.Certificate
		req    *nodev1.ApplyConfigRequest
	}{
		"the new cluster CA alone, which the node's certificate does not chain to": {admin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, next.Certificate)}},
		"cluster CAs without the caller's":                                         {nextAdmin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, clusterCA.Certificate)}},
		"a key":                                                                    {admin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both+next.Key)}},
		"a leaf":                                                                   {admin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both+leaf.Certificate)}},
		"a node issuer as a root":                                                  {admin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both+testNodeIssuer(t).Certificate)}},
		"cluster CAs with a node certificate":                                      {admin, &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both), NodeCertificate: []byte(renewed.Certificate), NodeKey: []byte(renewed.Key)}},
	} {
		_, err := s.ApplyConfig(asCaller(tc.caller), tc.req)
		if codeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid_argument", name, err)
		} else if strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: the error holds PEM: %v", name, err)
		}
	}
	if s.Certificate.ClusterCA() != clusterCA.Certificate {
		t.Fatal("a refused request changed the cluster CAs")
	}

	if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both)}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(s.Paths.StateDir, "chalkd", installstate.CAFile)); string(got) != both || s.Certificate.ClusterCA() != both {
		t.Errorf("the node trusts %q, want both cluster CAs", got)
	}
	if len(r.Calls) != 0 {
		t.Errorf("delivering cluster CAs ran %v", r.Calls)
	}
	if err := reach(); err != nil {
		t.Errorf("a client of the new cluster CA is refused once it is trusted: %v", err)
	}
	resp, err := s.Status(context.Background(), &nodev1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want, _ := pki.Fingerprints(both)
	var found bool
	for _, tr := range resp.Trust {
		if tr.Name == "cluster CA" {
			found = slices.Equal(tr.Fingerprints, want)
		}
	}
	if !found {
		t.Errorf("status trust = %v, want the cluster CAs %v", resp.Trust, want)
	}
	var clusterCAs int
	for _, c := range resp.Certificates {
		if c.Name == "cluster CA" {
			clusterCAs++
		}
		if c.Name == "node" && c.Issuer == "" {
			t.Error("the node certificate's status names no issuer")
		}
	}
	if clusterCAs != 2 {
		t.Errorf("status lists %d cluster CAs, want 2", clusterCAs)
	}

	// After a restart, chalkd still trusts what was delivered.
	again, err := LoadNodeCertificate(filepath.Join(s.Paths.StateDir, "chalkd"))
	if err != nil || again.ClusterCA() != both {
		t.Errorf("after a restart: %v", err)
	}
}

// coordinatorMaterials gives s the materials of a coordinator in the chalktest cluster lab, with
// nodeIssuer as the node issuer.
func coordinatorMaterials(t *testing.T, s *Server, nodeIssuer pki.CertKey) {
	t.Helper()
	ms := cutMaterials(t, secretstest.Cluster(t, "lab", time.Now()), nodeIssuer, true, "n1", time.Now())
	if err := materials.Write(materialsDir(s.Paths.StateDir), ms); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedTrustLeavesTheBaseline checks a trust bundle that is refused after the effects were
// loaded, here because it lacks the node issuer in the node's materials. The refusal must not leave
// a baseline, because the next delivery would then compare with a state that never changed
// anything. A baseline recorded by an earlier delivery that failed part way stays as it was.
func TestRefusedTrustLeavesTheBaseline(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	clusterCA, _ := testClusterCA()
	held, _ := pki.NewNodeIssuer(clusterCA, "lab", time.Now())
	coordinatorMaterials(t, s, held)
	_, admin := adminOf(t, clusterCA)
	refuse := func() {
		t.Helper()
		if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, clusterCA.Certificate)}); codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "the node's materials hold the node issuer") {
			t.Fatalf("a trust bundle without the held node issuer: %v, want a refusal", err)
		}
	}
	refuse()
	if _, err := os.Stat(s.Paths.EffectsBaseline); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("baseline after a refused delivery: %v", err)
	}
	earlier := `{"documents":[],"facts":{}}`
	write(t, s.Paths.EffectsBaseline, earlier)
	refuse()
	if got := readFile(t, s.Paths.EffectsBaseline); got != earlier {
		t.Errorf("baseline after a refused delivery = %s, want the earlier one %s", got, earlier)
	}
}

// TestTrustRefusedOnCommitLeavesTheBaseline checks cluster CAs that are refused after the delivery
// recorded its attempt, for example because they no longer verify the node by then. The attempt is
// removed from the baseline that an earlier, partly failed delivery recorded.
func TestTrustRefusedOnCommitLeavesTheBaseline(t *testing.T) {
	s, _ := configServer(t)
	earlier := `{"documents":[],"facts":{}}`
	write(t, s.Paths.EffectsBaseline, earlier)
	ctx := context.Background()
	d, err := s.planDelivery(ctx, applyRequest{msg: &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, s.Certificate.ClusterCA())}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.staged.Discard()
	other, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d.msg.Trust = withClusterCAs(s, other.Certificate)
	if _, _, err := d.commit(ctx); codeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("cluster CAs that do not verify the node: %v, want a refusal", err)
	}
	if got := readFile(t, s.Paths.EffectsBaseline); got != earlier {
		t.Errorf("baseline after a refused delivery = %s, want the earlier one %s", got, earlier)
	}
}

// TestCallsVerifyAgainstTheCurrentClusterCAs checks that each call is authorised by the cluster CAs
// the node trusts when the call arrives, not when its connection was opened. On a connection that
// stays open, a client is refused once the node stops trusting its root or its certificate expires.
func TestCallsVerifyAgainstTheCurrentClusterCAs(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	var skew atomic.Int64
	s.clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	clusterCA, _ := testClusterCA()
	next, _ := pki.NewClusterCA("lab", time.Now())
	// The new root signs the node issuer again with the same key, as in a cluster CA rotation.
	nextNodeIssuer, _ := pki.ResignNodeIssuer(next, testNodeIssuer(t), time.Now())
	oldClient, oldAdmin := adminOf(t, clusterCA)
	nextClient, nextAdmin := adminOf(t, next)
	both := pki.Bundle(clusterCA.Certificate, next.Certificate)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns atomic.Int32
	srv := &http.Server{
		Handler:   s.Handler(),
		TLSConfig: TLSConfig(s.Certificate.GetCertificate, s.Certificate.ClientCAs),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				conns.Add(1)
			}
		},
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	roots, _ := pki.BundlePool(both)
	open := func(cert *tls.Certificate) *client.Conn {
		c, err := client.Dial(ln.Addr().String(), client.Options{Verify: client.ByCA(roots, "n1"), Certificate: cert})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	info := func(c *client.Conn) error {
		_, err := c.Info(context.Background(), &nodev1.InfoRequest{})
		return err
	}
	// Two connections of the old root's admin, which both stay open.
	forInfo, forApply := open(oldClient), open(oldClient)
	for _, c := range []*client.Conn{forInfo, forApply} {
		if err := info(c); err != nil {
			t.Fatal(err)
		}
	}

	// The node now trusts only the new root, as at the end of a rotation.
	if err := s.Certificate.ReplaceTrust(withClusterCAs(s, both), oldAdmin); err != nil {
		t.Fatal(err)
	}
	renewed, _ := pki.IssueNode(nextNodeIssuer, pki.NodeNames{CommonName: "n1", DNSNames: []string{"n1"}}, time.Now())
	if err := s.Certificate.Replace(renewed.Certificate, renewed.Key, time.Now()); err != nil {
		t.Fatal(err)
	}
	final := withClusterCAs(s, next.Certificate)
	final.NodeIssuer = []byte(nextNodeIssuer.Certificate)
	if err := s.Certificate.ReplaceTrust(final, nextAdmin); err != nil {
		t.Fatal(err)
	}
	opened := conns.Load()

	if err := info(forInfo); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("Info on a connection of the old root: %v, want unauthenticated", err)
	}
	_, err = forApply.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, both)})
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("ApplyConfig on a connection of the old root: %v, want unauthenticated", err)
	}
	if got := s.Certificate.ClusterCA(); got != next.Certificate {
		t.Error("a client of the old root brought it back")
	}
	if got := conns.Load(); got != opened {
		t.Fatalf("the calls opened %d new connections; they were to reuse the old ones", got-opened)
	}
	if err := info(open(oldClient)); err == nil {
		t.Error("a new connection of the old root is served")
	}

	// A client whose certificate expires while its connection is open is refused from then on.
	current := open(nextClient)
	if err := info(current); err != nil {
		t.Fatal(err)
	}
	skew.Store(int64(2 * time.Hour))
	if err := info(current); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("Info with an expired certificate: %v, want unauthenticated", err)
	}
}

// TestTrustNotRecordedIsAnInternalError checks that if the node cannot write the cluster CAs to
// STATE, this is reported as an internal error and not as a bad request.
func TestTrustNotRecordedIsAnInternalError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s, _ := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	clusterCA, _ := testClusterCA()
	next, _ := pki.NewClusterCA("lab", time.Now())
	_, admin := adminOf(t, clusterCA)
	dir := filepath.Join(s.Paths.StateDir, "chalkd")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	_, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, pki.Bundle(clusterCA.Certificate, next.Certificate))})
	if codeOf(err) != connect.CodeInternal {
		t.Errorf("%v, want internal", err)
	}
	if s.Certificate.ClusterCA() != clusterCA.Certificate {
		t.Error("the node trusts cluster CAs it did not record")
	}
}

// TestApplyConfigRefusesBeforeItTrusts checks that the cluster CAs do not change if the request's
// config changes storage destructively. The config is checked before the node trusts anything new.
func TestApplyConfigRefusesBeforeItTrusts(t *testing.T) {
	s, _ := configServer(t)
	withNodeCertificate(t, s)
	clusterCA, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	next, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, admin := adminOf(t, clusterCA)
	before := s.Certificate.ClusterCA()
	destructive := strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1)
	req := &nodev1.ApplyConfigRequest{Config: destructive, Trust: withClusterCAs(s, pki.Bundle(clusterCA.Certificate, next.Certificate))}
	if _, err := s.ApplyConfig(asCaller(admin), req); err == nil || !strings.Contains(err.Error(), "VAR: size 1G instead of filling its disk; only a reinstall of n1 carries it out") {
		t.Fatalf("err = %v, want the destructive change refused", err)
	}
	if s.Certificate.ClusterCA() != before {
		t.Error("a refused request changed the cluster CAs")
	}
}

// TestApplyConfigRefusesTheFallbackSecretBeforeItTrusts checks that a missing or wrong fallback
// secret for a new encrypted volume is refused before the node trusts the cluster CAs in the same
// request.
func TestApplyConfigRefusesTheFallbackSecretBeforeItTrusts(t *testing.T) {
	for _, c := range []struct {
		name, secret, want string
		mismatch           bool
	}{
		{name: "missing", want: "no fallback secret was sent"},
		{name: "wrong", secret: "mistyped", want: "does not match the node's existing fallback keyslot", mismatch: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, r := installedServer(t, section("", ""), false)
			withNodeCertificate(t, s)
			if c.mismatch {
				mismatch(r)
			}
			clusterCA, err := testClusterCA()
			if err != nil {
				t.Fatal(err)
			}
			next, err := pki.NewClusterCA("lab", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			_, admin := adminOf(t, clusterCA)
			before := s.Certificate.ClusterCA()
			req := &nodev1.ApplyConfigRequest{FallbackSecret: c.secret, Trust: withClusterCAs(s, pki.Bundle(clusterCA.Certificate, next.Certificate))}
			if _, err := deliver(asCaller(admin), s, identityWith(section("", "ext4")), req); codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if s.Certificate.ClusterCA() != before {
				t.Error("a refused request changed the cluster CAs")
			}
			if changed := withoutChecks(r.Calls); len(changed) != 0 {
				t.Errorf("ran %v", changed)
			}
		})
	}
}

// A trust bundle is refused if its cluster CAs are for another cluster than the bundle says, or if
// they did not sign its node issuer. A valid bundle is accepted.
func TestTrustOfChecksTheClusterCA(t *testing.T) {
	now := time.Now()
	prod := secretstest.Cluster(t, "prod", now)
	edge := secretstest.Cluster(t, "edge", now)
	good, err := sdk.TrustBundleOf(prod)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trustOf(good); err != nil {
		t.Fatalf("prod's own bundle: %v", err)
	}
	renamed := proto.Clone(good).(*nodev1.TrustBundle)
	renamed.Cluster = "edge"
	if _, err := trustOf(renamed); err == nil || !strings.Contains(err.Error(), "the cluster CA chalkos cluster CA prod") {
		t.Errorf("renamed: %v", err)
	}
	mixed := proto.Clone(good).(*nodev1.TrustBundle)
	mixed.ClusterCa = []byte(edge.CABundle())
	mixed.Cluster = "edge"
	if _, err := trustOf(mixed); err == nil {
		t.Error("a node issuer of prod under edge's CA is taken")
	}
}

// During a cluster CA rotation, a node serves the new cluster CA's cross certificate after its own
// chain. A client that only trusts the old cluster CA can then verify a node certificate issued
// under the new one. The node takes the cross certificate from the delivered trust and still serves
// it after a restart. It stops when a trust without one is delivered.
//
// A cross certificate is refused if its CA is not in the bundle or if none of the bundle's CAs
// signed it.
func TestNodeServesTheCrossCertificate(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	old, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	_, admin := adminOf(t, old)
	now := time.Now()
	next, err := pki.NewClusterCA("lab", now)
	if err != nil {
		t.Fatal(err)
	}
	both := pki.Bundle(old.Certificate, next.Certificate)
	crossOf := func(signer pki.CertKey, ca string) string {
		t.Helper()
		cross, err := pki.CrossSign(signer, ca, 2, now)
		if err != nil {
			t.Fatal(err)
		}
		return cross
	}
	cross := crossOf(old, next.Certificate)
	withCross := func(bundle, cross string) *nodev1.TrustBundle {
		b := withClusterCAs(s, bundle)
		b.CrossSigned = []byte(cross)
		return b
	}
	stranger, err := pki.NewClusterCA("lab", now)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*nodev1.TrustBundle{
		"of a CA the bundle does not hold": withCross(old.Certificate, cross),
		"signed by no CA of the bundle":    withCross(both, crossOf(stranger, next.Certificate)),
		"a CA cross-signed by itself":      withCross(both, crossOf(next, next.Certificate)),
		"a leaf":                           withCross(both, cross+pki.EncodeCertificate(admin.Raw)),
	} {
		if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: b}); codeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid_argument", name, err)
		}
	}

	served := func(c *NodeCertificate) []*x509.Certificate {
		t.Helper()
		cert, err := c.GetCertificate(nil)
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
	if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: withCross(both, cross)}); err != nil {
		t.Fatal(err)
	}
	crossCert, _ := pki.ParseCertificate([]byte(cross))
	for name, c := range map[string]*NodeCertificate{"delivered": s.Certificate, "after a restart": mustLoad(t, s)} {
		if chain := served(c); len(chain) != 3 || !chain[2].Equal(crossCert) {
			t.Errorf("%s: serves %d certificates, want the chain and the cross certificate", name, len(chain))
		}
	}
	if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: withCross(both, "")}); err != nil {
		t.Fatal(err)
	}
	if chain := served(s.Certificate); len(chain) != 2 {
		t.Errorf("serves %d certificates once the trust holds no cross certificate, want 2", len(chain))
	}
}

// mustLoad loads the node certificate of s from disk, as chalkd does when it starts.
func mustLoad(t *testing.T, s *Server) *NodeCertificate {
	t.Helper()
	c, err := LoadNodeCertificate(filepath.Join(s.Paths.StateDir, "chalkd"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// chalkd writes trust.json before ca.crt. If a node stops between the two while it accepts a new
// cluster CA, it has a cross certificate of a cluster CA that is not in ca.crt yet. It must still
// start. Until the trust is delivered again, it trusts the old cluster CA and serves no cross
// certificate.
func TestLoadNodeCertificateAfterAnInterruptedAccept(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	withNodeCertificate(t, s)
	old, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	_, admin := adminOf(t, old)
	now := time.Now()
	next, err := pki.NewClusterCA("lab", now)
	if err != nil {
		t.Fatal(err)
	}
	cross, err := pki.CrossSign(old, next.Certificate, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	b := withClusterCAs(s, pki.Bundle(old.Certificate, next.Certificate))
	b.CrossSigned = []byte(cross)
	if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: b}); err != nil {
		t.Fatal(err)
	}
	// ca.crt was not written and still has only the old cluster CA.
	dir := filepath.Join(s.Paths.StateDir, "chalkd")
	if err := os.WriteFile(filepath.Join(dir, installstate.CAFile), []byte(old.Certificate), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadNodeCertificate(dir)
	if err != nil {
		t.Fatalf("chalkd does not start after an interrupted accept: %v", err)
	}
	if c.ClusterCA() != old.Certificate || len(c.Trust().GetCrossSigned()) != 0 {
		t.Errorf("trusts %q with cross certificate %q, want the old cluster CA alone", c.ClusterCA(), c.Trust().GetCrossSigned())
	}
	cert, err := c.GetCertificate(nil)
	if err != nil || len(cert.Certificate) != 2 {
		t.Errorf("serves %d certificates, %v; want the chain alone", len(cert.Certificate), err)
	}
}
