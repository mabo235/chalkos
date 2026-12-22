package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/lab/labtest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// coreLab is the metadata.name of the core cluster test's lab file, chalklab/core-lab.yaml.
// chalklab names the lab's state directory after it.
const coreLab = "core"

// coreCluster is the cluster in chalklab/core.yaml. Its node issuer is in the test secrets.
const coreCluster = "test"

// c2Address is c2's address on the lab network. Must match chalklab/core.yaml.
const c2Address = "192.168.100.12"

// agentPort is the port on which the chalktest agent serves node peers.
const agentPort = "50100"

// TestCoreCluster runs two nodes of the chalktest flavor with chalklab and checks what a cluster
// needs from the core:
//
//   - The nodes' clocks follow the cluster's TimeSync.
//   - The node certificates renew, for c2 through c1.
//   - After a rotation of the cluster CA and of the node issuer, the nodes refuse certificates of the
//     retired CAs.
//   - chalkd and the flavor's agent refuse a revoked node's certificate until the node is unrevoked.
func TestCoreCluster(t *testing.T) {
	requireEnv(t, append([]string{"CHALKLAB_CHALKLAB", "CHALKLAB_KVM_IMAGE_DIR"}, chalkdEnv...)...)
	dir := vmDir(t)
	ctx := context.Background()
	labtest.StartNTP(t)
	nodes, _, _, state := startLab(t, dir, coreLab, "core-lab.yaml")
	// The rotations update the secrets file, so all chalkctl calls from here on use a copy.
	t.Setenv("CHALKLAB_SECRETS", copySecrets(t, dir))
	// The lab's cluster files only have c1 and c2, with their forwarded ports.
	labFleet := filepath.Join(state, "chalkos.yaml")
	ctl := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		return chalkctl(t, nil, "", append(args, "--file", labFleet)...)
	}
	names := []string{"c1", "c2"}

	if !t.Run("ready", func(t *testing.T) {
		for _, name := range names {
			if err := installedNodeAnswers(nodes[name], name); err != nil {
				t.Fatal(err)
			}
			synchronised(t, ctl, name, labtest.NTPAddress)
			if out, err := ctl(t, "status", name); err != nil || strings.Contains(out, "failed unit") {
				t.Errorf("status of %s shows a failed unit: %v\n%s", name, err, out)
			}
		}
	}) {
		return
	}

	if !t.Run("renewals", func(t *testing.T) {
		// The test image renews the node certificate after each config delivery. c1 has the node
		// issuer with its key and signs its own certificate. c2 renews through chalkd on c1, at the
		// Endpoint issuer.
		certs := map[string]*x509.Certificate{}
		for _, name := range names {
			cert, err := peerCertificate(nodes[name].Addr)
			if err != nil {
				t.Fatal(err)
			}
			certs[name] = cert
		}
		if _, err := ctl(t, "config", "apply", "--materials"); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			renewed(t, name+"'s node certificate renewed by the node", nodes[name].Addr, certs[name], 2*time.Minute)
		}
		if out, err := ctl(t, "logs", "c1", "--unit", "chalkd.service"); err != nil || !strings.Contains(out, "issued a node certificate for c2") || strings.Contains(out, "issued a node certificate for c1") {
			t.Errorf("c1's journal does not show c2's renewal through c1 alone: %v", err)
		}
		// chalkctl node renew works for both nodes.
		for _, name := range names {
			before, err := peerCertificate(nodes[name].Addr)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ctl(t, "node", "renew", name); err != nil {
				t.Fatal(err)
			}
			renewed(t, name+"'s node certificate renewed", nodes[name].Addr, before, 2*time.Minute)
			// chalkctl verifies the new certificate with the cluster CA, through the node issuer.
			if out, err := ctl(t, "status", name); err != nil || strings.Contains(out, "renewal failing") {
				t.Errorf("status of %s after the renewal: %v\n%s", name, err, out)
			}
		}
	}) {
		return
	}

	if !t.Run("rotations", func(t *testing.T) { coreRotations(t, ctx, nodes, dir, labFleet, ctl) }) {
		return
	}

	t.Run("revocation", func(t *testing.T) { coreRevocation(t, ctx, nodes, ctl) })
}

// coreRotations rotates the cluster CA and then the node issuer.
//
// The cluster CA's rotation runs up to its finish, which waits for the old CA's client certificates
// to expire. Until then, a client file of the old cluster CA still verifies the nodes through the
// cross certificate that they serve, and the nodes accept its certificate. After --finish-now they
// refuse it. Client files issued during the rotation and after the finish can read the status of
// both nodes.
//
// After the node issuer's rotation, the nodes serve certificates of the new node issuer and refuse
// a node certificate of the old one.
func coreRotations(t *testing.T, ctx context.Context, nodes map[string]*node, dir, labFleet string, ctl func(*testing.T, ...string) (string, error)) {
	t.Helper()
	rotate := func(args ...string) string {
		t.Helper()
		out, err := ctl(t, append([]string{"rotate"}, args...)...)
		if err != nil {
			t.Fatalf("chalkctl rotate %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	reader := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if _, err := chalkctl(t, nil, "", "client", "new", "--cluster", coreCluster, "--name", "e2e-reader", "--role", "reader", "--out", path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// reads reads the node's status with a client file instead of the secrets file.
	reads := func(clientFile, name string) error {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(rctx, os.Getenv("CHALKLAB_CHALKCTL"), "status", name, "--file", labFleet, "--client", clientFile)
		// Use a directory without a secrets file.
		cmd.Dir = t.TempDir()
		_, err := runLogged(t, cmd)
		return err
	}

	oldReader := reader("reader-before-rotations.json")
	start := time.Now()
	ca := coreCluster + "/ca"
	if out := rotate(ca); !strings.Contains(out, "the finish waits until") {
		t.Fatalf("the cluster CA's rotation does not wait before its finish:\n%s", out)
	}
	// A client file issued during the rotation has both cluster CAs and a certificate of the new
	// one.
	during := reader("reader-during-rotation.json")
	for _, name := range []string{"c1", "c2"} {
		// The node serves a certificate of the node issuer, signed by the new cluster CA, and the
		// cross certificate. The old client file can therefore still verify it. The node accepts
		// the old client file's certificate until the finish.
		if err := reads(oldReader, name); err != nil {
			t.Errorf("a client file of the old cluster CA did not verify %s before the finish: %v", name, err)
		}
		if err := nodeAccepts(ctx, nodes[name].Addr, oldReader); err != nil {
			t.Errorf("%s refused the certificate of the old cluster CA before the finish: %v", name, err)
		}
	}
	rotate(ca, "--finish-now")
	newReader := reader("reader-after-rotation.json")
	for _, name := range []string{"c1", "c2"} {
		if err := nodeAccepts(ctx, nodes[name].Addr, oldReader); err == nil {
			t.Errorf("%s accepted the certificate of the old cluster CA after the finish", name)
		}
		for _, r := range []string{during, newReader} {
			if err := reads(r, name); err != nil {
				t.Errorf("%s read with %s after the finish: %v", name, filepath.Base(r), err)
			}
		}
	}
	t.Logf("the cluster CA's rotation took %v", time.Since(start).Round(time.Second))

	start = time.Now()
	oldNodeCert := nodeCertificate(t, coreCluster, "c2", time.Now())
	oldNodeIssuer := servedIssuer(t, nodes["c1"].Addr)
	rotate(coreCluster + "/node-issuer")
	for _, name := range []string{"c1", "c2"} {
		if issuer := servedIssuer(t, nodes[name].Addr); bytes.Equal(issuer, oldNodeIssuer) {
			t.Errorf("%s serves a certificate of the old node issuer after the node issuer's rotation", name)
		}
		if err := reads(newReader, name); err != nil {
			t.Errorf("status of %s after the node issuer's rotation: %v", name, err)
		}
	}
	// c1 no longer accepts a node certificate of the retired node issuer from c2.
	if err := nodeStatus(ctx, nodes["c1"], "c1", oldNodeCert); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("Status on c1 as c2's certificate of the old node issuer: %v, want unauthenticated", err)
	}
	if err := nodeStatus(ctx, nodes["c1"], "c1", nodeCertificate(t, coreCluster, "c2", time.Now())); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Status on c1 as c2's certificate of the new node issuer: %v, want permission denied", err)
	}
	t.Logf("the node issuer's rotation took %v", time.Since(start).Round(time.Second))
}

// coreRevocation revokes c2 for the whole cluster.
//
// Before the revocation, c1 accepts c2's node certificate as that of a node peer, which may not
// call a reader's procedures. Once the revocation is pushed, c1 refuses the certificate, because it
// was issued before the cutoff, and logs the refusal. chalkctl refuses to renew c2. After c2 is
// unrevoked, c1 accepts the certificate again and c2 renews.
func coreRevocation(t *testing.T, ctx context.Context, nodes map[string]*node, ctl func(*testing.T, ...string) (string, error)) {
	t.Helper()
	c1, c2 := nodes["c1"], nodes["c2"]
	// c1's chalktest agent connects to c2's with the node's certificate. The agents check it
	// against the node's public trust at each handshake.
	dial := func() error {
		out, err := ctl(t, "node", "hook", "c1", "agent-dial", "--arg", "address="+net.JoinHostPort(c2Address, agentPort))
		if err == nil && !strings.Contains(out, "reached the agent of c2") {
			err = fmt.Errorf("the agent reached another:\n%s", out)
		}
		return err
	}
	if err := dial(); err != nil {
		t.Errorf("c1's agent to c2's before the revocation: %v", err)
	}
	c2Cert := nodeCertificate(t, coreCluster, "c2", time.Now())
	if err := nodeStatus(ctx, c1, "c1", c2Cert); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("Status on c1 as c2's node certificate before the revocation: %v, want permission denied", err)
	}

	out, err := ctl(t, "node", "revoke", "c2", "--reason", "e2e")
	if err != nil {
		t.Fatalf("node revoke c2: %v", err)
	}
	if !strings.Contains(out, "pushed to 2 of 2 nodes") {
		t.Errorf("node revoke c2 does not say that it pushed the revocation to both nodes")
	}
	if err := nodeStatus(ctx, c1, "c1", c2Cert); connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "before the cutoff") {
		t.Errorf("Status on c1 as c2's node certificate after the revocation: %v, want unauthenticated, issued before the cutoff", err)
	}
	if out, err := ctl(t, "logs", "c1", "--unit", "chalkd.service"); err != nil || !strings.Contains(out, "rejected peer c2 ") {
		t.Errorf("c1's journal does not log c2's refusal: %v", err)
	}
	if err := dial(); err == nil {
		t.Error("c1's agent reached c2's after the revocation")
	}
	// The cutoff may still be in the future, because it was just set with a margin for the clocks.
	// The renewal must be refused all the same.
	if out, err := ctl(t, "node", "renew", "c2"); err == nil || !strings.Contains(out, "c2") || !strings.Contains(out, "cutoff") {
		t.Errorf("node renew c2 after the revocation: %v, want refused by its cutoff", err)
	}

	if _, err := ctl(t, "node", "unrevoke", "c2"); err != nil {
		t.Fatalf("node unrevoke c2: %v", err)
	}
	waitFor(t, time.Minute, "c1 to take c2's node certificate again", func() error {
		if err := nodeStatus(ctx, c1, "c1", c2Cert); connect.CodeOf(err) != connect.CodePermissionDenied {
			return fmt.Errorf("Status on c1 as c2's node certificate: %w", err)
		}
		return nil
	})
	waitFor(t, time.Minute, "c1's agent to reach c2's again", dial)
	before, err := peerCertificate(c2.Addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctl(t, "node", "renew", "c2"); err != nil {
		t.Fatalf("node renew c2 after it was unrevoked: %v", err)
	}
	renewed(t, "c2's node certificate renewed after it was unrevoked", c2.Addr, before, 2*time.Minute)
}

// synchronised waits until the node's status shows that chrony follows the NTP server at the
// address server.
func synchronised(t *testing.T, ctl func(*testing.T, ...string) (string, error), name, server string) {
	t.Helper()
	waitFor(t, 5*time.Minute, name+"'s clock to follow "+server, func() error {
		out, err := ctl(t, "status", name)
		if err != nil {
			return err
		}
		if !strings.Contains(out, "time: synchronised to "+server) {
			return fmt.Errorf("status of %s:\n%s", name, out)
		}
		return nil
	})
}

// peerCertificate returns the certificate the TLS server at addr presents.
func peerCertificate(addr string) (*x509.Certificate, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0], nil
}

// servedIssuer returns the key ID of the CA that issued the certificate of the TLS server at addr.
func servedIssuer(t *testing.T, addr string) []byte {
	t.Helper()
	cert, err := peerCertificate(addr)
	if err != nil {
		t.Fatal(err)
	}
	return cert.AuthorityKeyId
}

// renewed waits until the server at addr presents a different certificate than before, for the same
// names.
func renewed(t *testing.T, what, addr string, before *x509.Certificate, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, what, func() error {
		cert, err := peerCertificate(addr)
		if err != nil {
			return err
		}
		if cert.SerialNumber.Cmp(before.SerialNumber) == 0 {
			return errors.New("the certificate from before")
		}
		if !pki.NamesOf(cert).Equal(pki.NamesOf(before)) {
			return fmt.Errorf("renewed for %+v, not %+v", pki.NamesOf(cert), pki.NamesOf(before))
		}
		return nil
	})
}

// nodeCertificate issues a node certificate for name with the issue time issued, like the node
// would present it to a peer. The node issuer is that of the cluster's secrets file,
// CHALKLAB_SECRETS.
func nodeCertificate(t *testing.T, cluster, name string, issued time.Time) *tls.Certificate {
	t.Helper()
	s, err := readSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckCluster(cluster); err != nil {
		t.Fatal(err)
	}
	ck, err := pki.IssueNode(s.NodeIssuer.Current.CertKey(), pki.NodeNames{CommonName: name}, issued)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	if err != nil {
		t.Fatal(err)
	}
	return &pair
}

// nodeStatus calls Status on the node with the given certificate and verifies the node with the
// cluster CA of the secrets file. With a node peer's certificate, the call is authenticated and
// then denied, because Status is a reader's procedure.
func nodeStatus(ctx context.Context, n *node, name string, cert *tls.Certificate) error {
	c, err := dialInstalled(n, name, cert)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = c.Status(ctx, &nodev1.StatusRequest{})
	return err
}

// copySecrets copies the test's secrets file and its public half to a directory of the test, where
// chalkctl rotate can update them.
func copySecrets(t *testing.T, dir string) string {
	t.Helper()
	src := os.Getenv("CHALKLAB_SECRETS")
	to := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Base(src), strings.TrimSuffix(filepath.Base(src), ".json") + ".pub.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(src), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(to, filepath.Base(src))
}

// nodeAccepts calls Info on a node's chalkd to check whether it accepts the certificate of a client
// file. It does not verify the node, because the client file's cluster CAs may no longer be able
// to.
func nodeAccepts(ctx context.Context, addr, clientFile string) error {
	c, err := clientfile.Read(clientFile)
	if err != nil {
		return err
	}
	cert, err := c.TLSCertificate()
	if err != nil {
		return err
	}
	conn, err := client.Dial(addr, client.Options{Verify: client.AnyCertificate(), Certificate: cert})
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = conn.Info(ctx, &nodev1.InfoRequest{})
	return err
}
