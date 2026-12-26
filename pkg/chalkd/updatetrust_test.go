package chalkd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// TestUpdateTrust checks that an admin with a fencing token can store a newer bundle, and that
// connections it refuses are closed. An older bundle does not replace the node's newer lists. The
// call is refused for another cluster, for a reader, and without a fencing token once the node has
// seen one.
func TestUpdateTrust(t *testing.T) {
	s, _ := newTestServer(t, normal, vda)
	withNodeCertificate(t, s)
	clusterCA, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	cp2, err := pki.IssueNode(testNodeIssuer(t), pki.NodeNames{CommonName: "cp2"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp2Pair, err := tls.X509KeyPair([]byte(cp2.Certificate), []byte(cp2.Key))
	if err != nil {
		t.Fatal(err)
	}
	var presented []*x509.Certificate
	for _, der := range cp2Pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		presented = append(presented, cert)
	}
	cp2Cert := presented[0]
	// The daemon closes the connections of the peers that check refuses. Here cp2 has a connection.
	s.CloseRefused = func(check func([]*x509.Certificate) error) []string {
		if check(presented) != nil {
			return []string{"cp2 (1 connection)"}
		}
		return nil
	}
	adminPair, _ := adminOf(t, clusterCA)
	addr := serveTLS(t, s.Handler(), TLSConfig(s.Certificate.GetCertificate, s.Certificate.ClientCAs))
	admin := dial(t, addr, adminPair)
	defer admin.Close()

	cutoff := time.Now().Add(time.Minute)
	trust := testTrust(t)
	newer := withLists(trust, 4, revocationsOf(t, clusterCA, 13, clustersecrets.Revocation{Name: "cp2", IssuedBefore: cutoff}), retiredOf(t, clusterCA, 4))
	resp, err := admin.UpdateTrust(fencedCtx("lab/5"), &nodev1.UpdateTrustRequest{Trust: newer})
	if err != nil {
		t.Fatal(err)
	}
	if st := resp.State; st.GetRevocationsVersion() != 13 || st.GetRetiredVersion() != 4 || st.GetGeneration() != 4 || st.GetCluster() != "lab" {
		t.Errorf("state %v, want generation 4, revocations v13, retired v4", st)
	}
	if !slices.Equal(resp.Closed, []string{"cp2 (1 connection)"}) {
		t.Errorf("closed %v, want cp2's connection", resp.Closed)
	}
	if s.Certificate.CheckRevoked(cp2Cert) == nil {
		t.Error("the node does not refuse cp2")
	}

	older := withLists(trust, 3, revocationsOf(t, clusterCA, 12), retiredOf(t, clusterCA, 2))
	if resp, err = admin.UpdateTrust(fencedCtx("lab/5"), &nodev1.UpdateTrustRequest{Trust: older}); err != nil {
		t.Fatal(err)
	}
	if st := resp.State; st.GetRevocationsVersion() != 13 || st.GetRetiredVersion() != 4 || st.GetGeneration() != 4 {
		t.Errorf("an older bundle: state %v, want the node's newer one", st)
	}

	edgeCA, _ := pki.NewClusterCA("edge", time.Now())
	edgeIssuer, _ := pki.NewNodeIssuer(edgeCA, "edge", time.Now())
	edge := withLists(&nodev1.TrustBundle{ClusterCa: []byte(edgeCA.Certificate), Cluster: "edge", NodeIssuer: []byte(edgeIssuer.Certificate)}, 9, revocationsOf(t, edgeCA, 14), retiredOf(t, edgeCA, 5))
	_, err = admin.UpdateTrust(fencedCtx("lab/5"), &nodev1.UpdateTrustRequest{Trust: edge})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "the node belongs to cluster lab; ") {
		t.Errorf("another cluster's bundle: %v", err)
	}
	if _, err = admin.UpdateTrust(fencedCtx("lab/5"), &nodev1.UpdateTrustRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("no bundle: %v, want invalid_argument", err)
	}
	if _, err = admin.UpdateTrust(context.Background(), &nodev1.UpdateTrustRequest{Trust: newer}); !client.IsReason(err, reason.FenceRequired) {
		t.Errorf("without a fence: %v, want %s", err, reason.FenceRequired)
	}
	ck, err := pki.IssueClient(clusterCA, "reader", pki.RoleReader, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	readerPair, _ := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	reader := dial(t, addr, &readerPair)
	defer reader.Close()
	if _, err = reader.UpdateTrust(fencedCtx("lab/5"), &nodev1.UpdateTrustRequest{Trust: newer}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a reader: %v, want permission_denied", err)
	}
}

// TestApplyConfigTrustClosesRefusedConnections checks that a trust bundle in a delivery also closes
// the connections its lists refuse, like UpdateTrust.
func TestApplyConfigTrustClosesRefusedConnections(t *testing.T) {
	s, _ := installedServer(t, section("", ""), false)
	clusterCA, err := testClusterCA()
	if err != nil {
		t.Fatal(err)
	}
	var checked bool
	s.CloseRefused = func(check func([]*x509.Certificate) error) []string {
		checked = true
		return nil
	}
	_, admin := adminOf(t, clusterCA)
	b := withLists(s.Certificate.Trust(), 4, revocationsOf(t, clusterCA, 13), retiredOf(t, clusterCA, 4))
	if _, err := s.ApplyConfig(asCaller(admin), &nodev1.ApplyConfigRequest{Trust: b}); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Error("the delivery closed no refused connection")
	}
}
