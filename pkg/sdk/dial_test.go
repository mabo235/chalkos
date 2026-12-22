package sdk_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

func TestDialMaintenanceTrustsOnFirstUse(t *testing.T) {
	addr, fp := serveMaintenance(t)
	conn, info, got, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got != fp {
		t.Errorf("fingerprint %s, want %s", got, fp)
	}
	if info.Mode != nodev1.Mode_MODE_MAINTENANCE {
		t.Errorf("mode %s", info.Mode)
	}
}

// TestDialMaintenanceRefusesAnotherFingerprint proves that a wrong fingerprint fails with the
// fingerprint error and is not mapped to one of DialMaintenance's own errors.
func TestDialMaintenanceRefusesAnotherFingerprint(t *testing.T) {
	addr, _ := serveMaintenance(t)
	_, _, _, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Fingerprint: strings.Repeat("00", 32)})
	if err == nil {
		t.Fatal("dialled a node of another fingerprint")
	}
	if errors.Is(err, sdk.ErrBootstrapRefused) {
		t.Errorf("err %v, want it not mapped to ErrBootstrapRefused", err)
	}
	if errors.Is(err, sdk.ErrInstalled) {
		t.Errorf("err %v, want it not mapped to ErrInstalled", err)
	}
	if !strings.Contains(err.Error(), "fingerprint") {
		t.Errorf("err %v, want it to mention the fingerprint", err)
	}
}

func TestDialMaintenanceRefusesAnInstalledNode(t *testing.T) {
	addr, _, _ := serveNormal(t)
	conn, info, _, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Insecure: true})
	if !errors.Is(err, sdk.ErrInstalled) {
		t.Fatalf("err %v, want ErrInstalled", err)
	}
	if conn != nil {
		t.Error("ErrInstalled with a connection")
	}
	if info == nil || info.Mode != nodev1.Mode_MODE_NORMAL {
		t.Errorf("info = %v, want it returned with mode normal", info)
	}
}

// TestDialMaintenanceRefusesAnInstalledNodeByFingerprint proves that ErrInstalled is returned with
// the node's Info when the fingerprint was given explicitly, and not only with trust on first use.
func TestDialMaintenanceRefusesAnInstalledNodeByFingerprint(t *testing.T) {
	addr, fp, _ := serveNormal(t)
	conn, info, got, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Fingerprint: fp})
	if !errors.Is(err, sdk.ErrInstalled) {
		t.Fatalf("err %v, want ErrInstalled", err)
	}
	if conn != nil {
		t.Error("ErrInstalled with a connection")
	}
	if info == nil || info.Mode != nodev1.Mode_MODE_NORMAL {
		t.Errorf("info = %v, want it returned with mode normal", info)
	}
	if got != fp {
		t.Errorf("fingerprint %s, want %s", got, fp)
	}
}

// TestDialInstalledChecksTheName proves that the secrets' cluster CAs reach an installed node only
// under its own name.
func TestDialInstalledChecksTheName(t *testing.T) {
	addr, _, secrets := serveNormal(t)
	cert, err := sdk.AdminCertificate(secrets, "sdk-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, info, err := sdk.DialInstalled(context.Background(), addr, secrets, "n1", cert)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if info.NodeName != "n1" || len(info.RootHash) == 0 {
		t.Errorf("info = %v, want n1's with its root hash", info)
	}
	conn, info, err = sdk.DialInstalled(context.Background(), addr, secrets, "n2", cert)
	if !errors.Is(err, sdk.ErrOtherNode) || conn != nil || info != nil {
		t.Fatalf("n1 dialled as n2: %v, %v", info, err)
	}
}

// TestDialInstalledRefusesANodeInMaintenance proves that a node in maintenance mode, whose
// certificate no cluster CA issued, is reported as not installed. The error keeps the verification
// failure.
func TestDialInstalledRefusesANodeInMaintenance(t *testing.T) {
	secrets := secretstest.Cluster(t, "lab", time.Now())
	addr := sdktest.Serve(t, sdktest.Maintenance(), secrets.CA.Current.CertKey(), pki.CertKey{}, "", nil).Addr
	cert, err := sdk.AdminCertificate(secrets, "sdk-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, info, err := sdk.DialInstalled(context.Background(), addr, secrets, "n1", cert)
	if !errors.Is(err, sdk.ErrNotInstalled) || conn != nil || info != nil {
		t.Fatalf("dialled a node in maintenance mode as installed: %v, %v", info, err)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("err %v, want it to wrap the verification's failure", err)
	}
}

// TestDialInstalledRefusesAnotherCluster proves that a node with a certificate from another
// cluster's CA is reported neither as installed under another name nor as in maintenance mode. This
// holds whether or not the certificate carries the name dialled.
func TestDialInstalledRefusesAnotherCluster(t *testing.T) {
	addr, _, _ := serveNormal(t)
	other := secretstest.Cluster(t, "lab", time.Now())
	cert, err := sdk.AdminCertificate(other, "sdk-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"n1", "n2"} {
		_, _, err = sdk.DialInstalled(context.Background(), addr, other, name, cert)
		if err == nil || errors.Is(err, sdk.ErrNotInstalled) || errors.Is(err, sdk.ErrOtherNode) {
			t.Errorf("as %s: err %v, want the verification's failure", name, err)
		}
	}
}

// TestDialMaintenancePicksTheBootstrapClient proves that a node whose image carries a Bootstrap CA
// gets the client certificate that this CA issued. Any other node gets the last certificate
// offered.
func TestDialMaintenancePicksTheBootstrapClient(t *testing.T) {
	secrets := generateSecrets(t)
	admin, err := sdk.AdminCertificate(secrets, "chalkctl", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := pki.NewCA("acme bootstrap 2027", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewCA("acme bootstrap 2037", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offered := []tls.Certificate{bootstrapClient(t, other, "new-installer"), bootstrapClient(t, bootstrap, "prod-installer"), *admin}
	// presented records the indexes that Trust.Presented reports.
	var mu sync.Mutex
	var presented []int
	reset := func() {
		mu.Lock()
		defer mu.Unlock()
		presented = nil
	}
	trust := sdk.Trust{Insecure: true, ClientCertificates: offered, Presented: func(i int) {
		mu.Lock()
		defer mu.Unlock()
		presented = append(presented, i)
	}}
	for _, c := range []struct {
		name string
		ca   pki.CertKey
		want int
	}{{"its own Bootstrap CA", bootstrap, 1}, {"the cluster CA", secrets.CA.Current.CertKey(), 2}} {
		reset()
		addr := sdktest.Serve(t, sdktest.Maintenance(), c.ca, pki.CertKey{}, "", nil).Addr
		conn, info, _, err := sdk.DialMaintenance(context.Background(), addr, trust)
		if err != nil {
			t.Fatalf("an image of %s: %v", c.name, err)
		}
		conn.Close()
		if info.Mode != nodev1.Mode_MODE_MAINTENANCE {
			t.Errorf("an image of %s: mode %v", c.name, info.Mode)
		}
		mu.Lock()
		if len(presented) == 0 || slices.ContainsFunc(presented, func(i int) bool { return i != c.want }) {
			t.Errorf("an image of %s: presented %v, want %d alone", c.name, presented, c.want)
		}
		mu.Unlock()
	}
	reset()
	addr, _ := serveMaintenance(t)
	conn, _, _, err := sdk.DialMaintenance(context.Background(), addr, trust)
	if err != nil {
		t.Fatalf("an image without a Bootstrap CA: %v", err)
	}
	conn.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(presented) != 0 {
		t.Errorf("an image without a Bootstrap CA: Presented reported %v", presented)
	}
}

// TestDialMaintenanceMapsARefusedCertificate proves that the call fails with ErrBootstrapRefused,
// and names the CA the node asks for, when the node's Bootstrap CA issued none of the client
// certificates.
func TestDialMaintenanceMapsARefusedCertificate(t *testing.T) {
	bootstrap, err := pki.NewCA("acme bootstrap 2037", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	addr := sdktest.Serve(t, sdktest.Maintenance(), bootstrap, pki.CertKey{}, "", nil).Addr
	admin, err := sdk.AdminCertificate(generateSecrets(t), "chalkctl", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, _, _, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Insecure: true, ClientCertificates: []tls.Certificate{*admin}})
	if conn != nil {
		defer conn.Close()
	}
	if !errors.Is(err, sdk.ErrBootstrapRefused) || !strings.Contains(err.Error(), "acme bootstrap 2037") {
		t.Fatalf("err %v, want ErrBootstrapRefused naming the node's Bootstrap CA", err)
	}
}

// TestDialMaintenanceWithoutACertificateIsNotBootstrapRefused proves that a handshake that fails
// because the client has no certificate is not mapped to ErrBootstrapRefused.
func TestDialMaintenanceWithoutACertificateIsNotBootstrapRefused(t *testing.T) {
	addr := serveMaintenanceWithClusterCA(t)
	conn, _, _, err := sdk.DialMaintenance(context.Background(), addr, sdk.Trust{Insecure: true})
	if conn != nil {
		defer conn.Close()
	}
	if err == nil {
		t.Fatal("dialled a node that requires a client certificate without presenting one")
	}
	if errors.Is(err, sdk.ErrBootstrapRefused) {
		t.Errorf("err %v, want it not mapped to ErrBootstrapRefused since no certificate was presented", err)
	}
}

// TestDialRefusesTwoWaysToPresent proves that Dial refuses a certificate together with the trust's
// ClientCertificates.
func TestDialRefusesTwoWaysToPresent(t *testing.T) {
	admin, err := sdk.AdminCertificate(generateSecrets(t), "chalkctl", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sdk.Dial("127.0.0.1:0", sdk.Trust{Insecure: true, ClientCertificates: []tls.Certificate{*admin}}, admin); err == nil {
		t.Fatal("dialled with a certificate and ClientCertificates")
	}
}

// TestTrustRefusesNoMode proves that a Trust without a fingerprint, cluster CAs or insecure is
// refused.
func TestTrustRefusesNoMode(t *testing.T) {
	if _, err := sdk.Dial("127.0.0.1:0", sdk.Trust{}, nil); err == nil {
		t.Fatal("dialled with a trust that names no mode")
	}
}

// TestTrustRefusesTwoModes proves that a Trust with more than one of a fingerprint, cluster CAs and
// insecure is refused as ambiguous.
func TestTrustRefusesTwoModes(t *testing.T) {
	if _, err := sdk.Dial("127.0.0.1:0", sdk.Trust{Fingerprint: strings.Repeat("00", 32), Insecure: true}, nil); err == nil {
		t.Fatal("dialled with a trust that names two modes")
	}
}

// TestDialMaintenanceRefusesAnAmbiguousTrust covers the trusts that DialMaintenance refuses before
// it dials. These set both or neither of a fingerprint and insecure, set a cluster CA, or set
// Untrusted.
func TestDialMaintenanceRefusesAnAmbiguousTrust(t *testing.T) {
	pool := x509.NewCertPool()
	for _, tc := range []struct {
		name string
		t    sdk.Trust
	}{
		{"neither a fingerprint nor insecure", sdk.Trust{}},
		{"both a fingerprint and insecure", sdk.Trust{Fingerprint: strings.Repeat("00", 32), Insecure: true}},
		{"a cluster CA", sdk.Trust{Insecure: true, ClusterCAs: pool}},
		{"Untrusted", sdk.Trust{Insecure: true, Untrusted: func(error, bool) error { return nil }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := sdk.DialMaintenance(context.Background(), "127.0.0.1:0", tc.t); err == nil {
				t.Fatalf("dialled maintenance with a trust naming %s", tc.name)
			}
		})
	}
}

// serveMaintenance serves a chalkd in maintenance mode that accepts any client, as an image without
// a Bootstrap CA does. It returns the address and the fingerprint of the self-signed certificate.
func serveMaintenance(t *testing.T) (addr, fingerprint string) {
	t.Helper()
	s := sdktest.Maintenance()
	s.AnyClient = true
	node := sdktest.Serve(t, s, pki.CertKey{}, pki.CertKey{}, "", nil)
	return node.Addr, node.Fingerprint
}

// serveMaintenanceWithClusterCA serves a chalkd in maintenance mode that only accepts client
// certificates of its own Bootstrap CA. That CA belongs to none of the test's secrets. It returns
// the address.
func serveMaintenanceWithClusterCA(t *testing.T) string {
	t.Helper()
	osca, err := pki.NewClusterCA("lab", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return sdktest.Serve(t, sdktest.Maintenance(), osca, pki.CertKey{}, "", nil).Addr
}

// serveNormal serves a chalkd in normal mode with a node certificate for n1. It returns the
// address, the certificate's fingerprint and the secrets of its cluster. It also accepts clients
// without a certificate, because these tests check the node's certificate and not the caller's.
func serveNormal(t *testing.T) (addr, fingerprint string, secrets clustersecrets.Secrets) {
	t.Helper()
	secrets = secretstest.Cluster(t, "lab", time.Now())
	s := &chalkd.Server{Mode: nodev1.Mode_MODE_NORMAL, AnyClient: true}
	node := sdktest.Serve(t, s, secrets.CA.Current.CertKey(), secretstest.NodeIssuer(t, secrets), "n1", nil)
	return node.Addr, node.Fingerprint, secrets
}

// TestDialRefusesANodeOfAnotherCluster proves that a node is refused when another cluster's node
// issuer issued its certificate. The cluster CA of the secrets did not sign that node issuer.
func TestDialRefusesANodeOfAnotherCluster(t *testing.T) {
	secrets := secretstest.Cluster(t, "lab", time.Now())
	edge := secretstest.Cluster(t, "edge", time.Now())
	s := &chalkd.Server{Mode: nodev1.Mode_MODE_NORMAL, AnyClient: true}
	addr := sdktest.Serve(t, s, edge.CA.Current.CertKey(), edge.NodeIssuer.Current.CertKey(), "cp9", nil).Addr
	cert, err := sdk.AdminCertificate(secrets, "sdk-test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sdk.DialInstalled(context.Background(), addr, secrets, "cp9", cert); err == nil {
		t.Error("a node of edge dialled as one of lab")
	}
}

// TestInstallHeaderCarriesTheTrustBundle proves that the install header carries the trust bundle of
// the node's cluster, and that the node issuer in it issued the node's certificate.
func TestInstallHeaderCarriesTheTrustBundle(t *testing.T) {
	secrets := secretstest.Cluster(t, "lab", time.Now())
	d := sdk.Delivery{}
	d.Identity.Storage.Fallback = storage.FallbackNone
	h, err := sdk.NewInstallHeader(sdk.InstallRequest{Secrets: secrets, Node: "n1"}, d)
	if err != nil {
		t.Fatal(err)
	}
	nodeIssuer := secretstest.NodeIssuer(t, secrets)
	if tr := h.Trust; tr == nil || tr.Cluster != "lab" || string(tr.ClusterCa) != secrets.CABundle() || string(tr.NodeIssuer) != nodeIssuer.Certificate {
		t.Fatalf("trust = %v", h.Trust)
	}
	if _, err := pki.VerifyNode(string(h.NodeCertificate), string(h.NodeKey), secrets.CABundle(), time.Now()); err != nil || !strings.HasSuffix(string(h.NodeCertificate), nodeIssuer.Certificate) {
		t.Errorf("the node certificate is not lab's node issuer's: %v", err)
	}
}

// TestTrustBundleCarriesTheLists proves that the trust bundle carries the secrets' cluster name,
// cluster CA and signed lists, and that the lists verify under that CA.
func TestTrustBundleCarriesTheLists(t *testing.T) {
	s := secretstest.Cluster(t, "prod", time.Now())
	if _, err := s.Revoke("cp2", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	b, err := sdk.TrustBundleOf(s)
	if err != nil {
		t.Fatal(err)
	}
	if b.GetCluster() != "prod" || string(b.GetClusterCa()) != s.CABundle() {
		t.Errorf("bundle of cluster %q with %d bytes of cluster CAs", b.GetCluster(), len(b.GetClusterCa()))
	}
	cas, err := pki.ParseBundle(string(b.GetClusterCa()))
	if err != nil {
		t.Fatal(err)
	}
	if err := pki.VerifyList(cas, b.GetRevocations().GetList(), b.GetRevocations().GetSignature()); err != nil {
		t.Errorf("the revocations do not verify under the bundle's cluster CA: %v", err)
	}
	if b.GetGeneration() != s.TrustGeneration || b.GetGeneration() == 0 {
		t.Errorf("generation %d, want %d", b.GetGeneration(), s.TrustGeneration)
	}
	if r := b.GetRevocations(); r.GetVersion() != 2 || string(r.GetList()) != string(s.Revocations.List) || string(r.GetSignature()) != string(s.Revocations.Signature) {
		t.Errorf("revocations %v", r)
	}
	if r := b.GetRetired(); r.GetVersion() != 1 || string(r.GetList()) != string(s.Retired.List) {
		t.Errorf("retired %v", r)
	}
}
