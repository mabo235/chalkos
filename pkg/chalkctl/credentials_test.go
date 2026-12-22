package chalkctl

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// writeConfig writes a client file of the test cluster with the role and returns its path. It is
// valid for validity, starting at now.
func (ta *testApp) writeConfig(t *testing.T, name string, role pki.Role, validity time.Duration, now time.Time) string {
	t.Helper()
	return ta.writeConfigOf(t, ta.secrets, name, role, validity, now)
}

// writeConfigOf is writeConfig for the cluster of the secrets s.
func (ta *testApp) writeConfigOf(t *testing.T, s clustersecrets.Secrets, name string, role pki.Role, validity time.Duration, now time.Time) string {
	t.Helper()
	c, err := clientfile.New(name, role, s.CA.Current.CertKey(), s.CABundle(), s.Cluster, validity, now)
	if err != nil {
		t.Fatal(err)
	}
	data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(ta.dir, name+".json")
	writeFile(t, path, string(data))
	return path
}

// withoutSecrets removes the secrets file beside the cluster files.
func (ta *testApp) withoutSecrets(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(ta.dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
}

// TestConfigNew proves that the secrets file is enough to issue a client file, without cluster
// files. The client file contains the name of the secrets' cluster.
func TestConfigNew(t *testing.T) {
	ta := newTestApp(t)
	out := filepath.Join(ta.dir, "alice.json")
	args := []string{"client", "new", "--name", "alice", "--role", "operator", "--ttl", "720h", "--out", out}
	if err := ta.run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	c, err := clientfile.Read(out)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := c.Leaf()
	if c.Name != "alice" || c.Role != pki.RoleOperator || c.ClusterCA != ta.secrets.CA.Current.Certificate || c.Cluster != "lab" {
		t.Errorf("client file %v", c)
	}
	if got := time.Until(leaf.NotAfter).Round(time.Hour); got != 720*time.Hour {
		t.Errorf("the certificate lasts %v", got)
	}
	if err := ta.run(context.Background(), append(slices.Clone(args), "--cluster", "other", "--overwrite")); err == nil || !strings.Contains(err.Error(), "the secrets file is cluster lab's, not other's") {
		t.Errorf("client new --cluster other: %v, want the secrets file of lab refused", err)
	}
	if info, _ := os.Stat(out); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if err := ta.run(context.Background(), args); err == nil || !strings.Contains(err.Error(), "--overwrite") {
		t.Errorf("err = %v, want a refusal to overwrite naming --overwrite", err)
	}
	if err := ta.run(context.Background(), append(args, "--overwrite")); err != nil {
		t.Errorf("--overwrite: %v", err)
	}
	// Without --ttl the certificate has the default lifetime of its role.
	for role, want := range map[string]time.Duration{"admin": 30 * 24 * time.Hour, "operator": 90 * 24 * time.Hour, "reader": 365 * 24 * time.Hour} {
		out := filepath.Join(ta.dir, role+".json")
		if err := ta.run(context.Background(), []string{"client", "new", "--name", "carol", "--role", role, "--out", out}); err != nil {
			t.Fatal(err)
		}
		c, err := clientfile.Read(out)
		if err != nil {
			t.Fatal(err)
		}
		leaf, _ := c.Leaf()
		if got := time.Until(leaf.NotAfter).Round(time.Hour); got != want {
			t.Errorf("the default certificate of the %s role lasts %v, want %v", role, got, want)
		}
	}
	for _, bad := range [][]string{{"--name", "x", "--role", "root"}, {"--role", "reader"}, {"--name", "x", "--role", "node"}} {
		args := append([]string{"client", "new", "--out", filepath.Join(ta.dir, "bad.json")}, bad...)
		if err := ta.run(context.Background(), args); err == nil {
			t.Errorf("client new %v: accepted", bad)
		}
	}
}

// TestClientNewRefusesARetiredName proves that no client file is issued for a retired name, because
// nodes would refuse it.
func TestClientNewRefusesARetiredName(t *testing.T) {
	ta := newTestApp(t)
	ta.changeSecrets(t, func(s *clustersecrets.Secrets) error {
		_, err := s.Retire("mallory")
		return err
	})
	out := filepath.Join(ta.dir, "mallory.json")
	err := ta.run(context.Background(), []string{"client", "new", "--name", "mallory", "--role", "admin", "--out", out})
	if want := "mallory is retired; a retired name can't be issued again"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("client new = %v, want %q", err, want)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("client new wrote a file for a retired name")
	}
}

// TestClientNewRecordsTheLongestLifetime proves that a longer --ttl raises the longest client
// lifetime in the secrets file and a shorter one never lowers it. Pruning relies on it to keep a
// cutoff until the clients it covers have expired.
func TestClientNewRecordsTheLongestLifetime(t *testing.T) {
	ta := newTestApp(t)
	issue := func(ttl string) {
		t.Helper()
		out := filepath.Join(ta.dir, "dash-"+ttl+".json")
		if err := ta.run(context.Background(), []string{"client", "new", "--name", "dash", "--role", "reader", "--ttl", ttl, "--out", out}); err != nil {
			t.Fatal(err)
		}
	}
	issue("17520h")
	s := ta.readSecrets(t)
	if got := time.Duration(s.LongestClientLifetime); got != 17520*time.Hour {
		t.Fatalf("recorded %v after a two-year client, want 17520h", got)
	}
	version := s.StoreVersion
	issue("24h")
	if s := ta.readSecrets(t); time.Duration(s.LongestClientLifetime) != 17520*time.Hour || s.StoreVersion != version {
		t.Errorf("a shorter client changed the file: lifetime %v, store version %d → %d", time.Duration(s.LongestClientLifetime), version, s.StoreVersion)
	}
}

// A secrets file from standard input cannot record a client lifetime. client new therefore refuses
// a --ttl longer than the recorded one, explains how to raise it, and writes no file. Otherwise a
// cluster CA rotation could finish and drop the old CA before that client expired. A --ttl within
// the recorded lifetime is accepted.
func TestClientNewFromStdinRefusesAnUnrecordedLifetime(t *testing.T) {
	ta := newTestApp(t)
	data, err := os.ReadFile(filepath.Join(ta.dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(ta.dir, "long.json")
	ta.stdin = bytes.NewReader(data)
	err = ta.run(context.Background(), []string{"client", "new", "--name", "dash", "--role", "reader", "--ttl", "17520h", "--secrets", "-", "--out", out})
	if err == nil || !strings.Contains(err.Error(), "longest client lifetime") || !strings.Contains(err.Error(), "writable secrets file") {
		t.Errorf("client new --ttl 17520h from stdin = %v, want a refusal naming a writable secrets file", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("client new wrote a file for an unrecorded lifetime")
	}
	ta.stdin = bytes.NewReader(data)
	if err := ta.run(context.Background(), []string{"client", "new", "--name", "dash", "--role", "reader", "--ttl", "720h", "--secrets", "-", "--out", out}); err != nil {
		t.Errorf("client new --ttl 720h from stdin: %v", err)
	}
}

// TestClientNewWithAReadOnlySecretsFile proves that the default client of every role can be issued
// from a read-only secrets file. Cutoffs are always kept for at least the lifetime of a node
// certificate, and no default client lifetime is longer, so nothing has to be recorded.
func TestClientNewWithAReadOnlySecretsFile(t *testing.T) {
	ta := newTestApp(t)
	if err := os.Chmod(ta.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ta.dir, 0o755) })
	out := t.TempDir()
	for role := range clientValidity {
		path := filepath.Join(out, string(role)+".json")
		if err := ta.run(context.Background(), []string{"client", "new", "--name", "ops", "--role", string(role), "--out", path}); err != nil {
			t.Errorf("client new --role %s: %v", role, err)
		}
	}
}

func TestClientFileRole(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	reader := ta.writeConfig(t, "alice", pki.RoleReader, time.Hour*24*365, time.Now())
	ta.withoutSecrets(t)

	if err := ta.run(context.Background(), ta.args([]string{"status", "n1", "--client", reader}, addr)); err != nil {
		t.Errorf("status as a reader: %v", err)
	}
	if err := ta.run(context.Background(), ta.args([]string{"node", "reboot", "n1", "--client", reader}, addr)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("reboot as a reader: %v, want permission denied", err)
	}
	// Commands that need the secrets file do not accept a client file.
	if err := ta.run(context.Background(), ta.args([]string{"config", "apply", "n1", "--client", reader}, addr)); err == nil {
		t.Error("config apply ran with a client file")
	}
}

// TestCredentialChoice proves the order of credentials: --client or --secrets, but never both, then
// the context's client file, then its secrets file. A secrets file that is only nearby is never
// read.
func TestCredentialChoice(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	reader := ta.writeConfig(t, "alice", pki.RoleReader, time.Hour*24*365, time.Now())
	secrets := filepath.Join(ta.dir, "secrets.json")
	ta.setContext(t, "lab", contexts.Context{Client: reader})
	// This runner does not add the test's --secrets flag.
	reboot := func(args ...string) error {
		return ta.app.run(context.Background(), append(ta.args([]string{"node", "reboot", "n1"}, addr), args...))
	}

	if err := reboot(); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("with the context's reader: %v, want the reader refused", err)
	}
	// --secrets wins over the context.
	if err := reboot("--secrets", secrets); err != nil {
		t.Errorf("with --secrets: %v", err)
	}
	if err := reboot("--client", reader); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("with --client: %v, want the reader refused", err)
	}
	// With both, one would silently go unread, such as standard input for "--secrets -".
	if err := reboot("--client", reader, "--secrets", secrets); !errors.Is(err, cli.ErrUsage) || !strings.Contains(err.Error(), "pass --secrets or --client, not both") {
		t.Errorf("with --client and --secrets: %v, want a usage error", err)
	}
	// The context's client file wins over its secrets file, which is used only without a client
	// file.
	ta.setContext(t, "lab", contexts.Context{Client: reader, Secrets: secrets})
	if err := reboot(); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("with the context's client and secrets file: %v, want the reader refused", err)
	}
	ta.setContext(t, "lab", contexts.Context{Secrets: secrets})
	if err := reboot(); err != nil {
		t.Errorf("with the context's secrets file alone: %v", err)
	}
	// Without credentials in the context the command fails. It does not read the secrets file in
	// the directory.
	ta.setContext(t, "lab", contexts.Context{})
	if err := reboot(); err == nil || !strings.Contains(err.Error(), "--client") || !strings.Contains(err.Error(), "--secrets") {
		t.Errorf("without credentials: %v, want an error naming --client and --secrets", err)
	}
	operator := ta.writeConfig(t, "bob", pki.RoleOperator, time.Hour*24*365, time.Now())
	ta.setContext(t, "lab", contexts.Context{Client: operator})
	if err := reboot(); err != nil {
		t.Errorf("with the context's operator: %v", err)
	}
	// $CHALKOSCONTEXT and --context select a context other than the current one.
	ta.setContext(t, "readers", contexts.Context{Client: reader})
	ta.setContext(t, "lab", contexts.Context{Client: operator})
	t.Setenv(contexts.Env, "readers")
	if err := reboot(); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("with $CHALKOSCONTEXT=readers: %v, want the reader refused", err)
	}
	if err := reboot("--context", "lab"); err != nil {
		t.Errorf("with --context lab over $CHALKOSCONTEXT: %v", err)
	}
	if err := reboot("--context", "lab2"); err == nil || err.Error() != "context lab2 does not exist; chalkctl context list shows the contexts" {
		t.Errorf("with --context lab2: %v, want a missing context named", err)
	}
}

func TestClientFileExpiry(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	soon := ta.writeConfig(t, "alice", pki.RoleReader, 10*24*time.Hour, time.Now())
	if err := ta.run(context.Background(), ta.args([]string{"status", "n1", "--client", soon}, addr)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ta.stderr.String(), "warning") {
		t.Errorf("stderr = %q, want no warning for a certificate in the first third of its lifetime", ta.stderr)
	}

	old := newTestAppAt(t, time.Now().Add(-48*time.Hour))
	oldNode, _ := installedNode(t, old, nil)
	oldAddr := old.startNode(t, oldNode)
	// A 30-hour certificate with 9 hours left is in the last third of its lifetime.
	soon = old.writeConfig(t, "alice", pki.RoleReader, 30*time.Hour, time.Now().Add(-21*time.Hour))
	if err := old.run(context.Background(), old.args([]string{"status", "n1", "--client", soon}, oldAddr)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(old.stderr.String(), "warning: the certificate of "+soon+" expires on") || !strings.Contains(old.stderr.String(), "chalkctl client new") {
		t.Errorf("stderr = %q, want a warning naming chalkctl client new", old.stderr)
	}

	expired := old.writeConfig(t, "carol", pki.RoleReader, time.Hour, time.Now().Add(-47*time.Hour))
	err := old.run(context.Background(), old.args([]string{"status", "n1", "--client", expired}, addr))
	if err == nil || !strings.Contains(err.Error(), "the certificate of "+expired+" expired on") || !strings.Contains(err.Error(), "issue a new one with chalkctl client new") {
		t.Errorf("err = %v, want the expired client file named", err)
	}
}

// TestExpiresSoon proves that the warning starts in the last third of a certificate's lifetime: 8
// hours before the end for one day, 4 months for one year.
func TestExpiresSoon(t *testing.T) {
	issued := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		validity, age time.Duration
		want          bool
	}{
		{24 * time.Hour, 15 * time.Hour, false},
		{24 * time.Hour, 17 * time.Hour, true},
		{365 * 24 * time.Hour, 240 * 24 * time.Hour, false},
		{365 * 24 * time.Hour, 245 * 24 * time.Hour, true},
	} {
		leaf := &x509.Certificate{NotBefore: issued, NotAfter: issued.Add(c.validity)}
		if got := expiresSoon(leaf, issued.Add(c.age)); got != c.want {
			t.Errorf("expiresSoon of a %v certificate after %v = %v, want %v", c.validity, c.age, got, c.want)
		}
	}
}

func TestClientFileWithoutFleetDocuments(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	reader := ta.writeConfig(t, "alice", pki.RoleReader, time.Hour*24*365, time.Now())
	ta.withoutSecrets(t)
	// Without cluster files, --address reaches the node, and the certificate must contain the
	// node's name.
	without := func(args ...string) []string {
		return append(args, "--client", reader, "--address", addr)
	}
	if err := ta.run(context.Background(), without("status", "n1")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ta.stdout.String(), "no cluster files to compare it with") {
		t.Errorf("stdout = %q", ta.stdout)
	}
	if err := ta.run(context.Background(), without("status", "n9")); err == nil || !strings.Contains(err.Error(), "not n9") {
		t.Errorf("a node of another name: %v", err)
	}
	if err := ta.run(context.Background(), without("storage", "reset", "n1", "var")); err == nil || !strings.Contains(err.Error(), "cluster files") {
		t.Errorf("storage reset: %v, want a refusal naming the cluster files", err)
	}
}

// TestClientFileOfAnotherCluster proves that the error names the client file and the side that
// failed when a TLS handshake fails for lack of trust. Either the cluster CA in the client file
// does not verify the node, or the node refuses a certificate its cluster CA did not issue. Unary
// and streaming calls both fail, with and without cluster files.
func TestClientFileOfAnotherCluster(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	foreign := secretstest.Cluster(t, "lab", time.Now())
	clientFile := func(file, trusted string) string {
		c, err := clientfile.New("dave", pki.RoleAdmin, foreign.CA.Current.CertKey(), trusted, "lab", time.Hour, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		data, _ := c.Encode()
		path := filepath.Join(ta.dir, file)
		writeFile(t, path, string(data))
		return path
	}
	// other is a client file of another cluster. refused also trusts this node's cluster CA, but
	// its certificate comes from the other cluster CA.
	other := clientFile("other.json", foreign.CABundle())
	refused := clientFile("refused.json", pki.Bundle(foreign.CA.Current.Certificate, ta.secrets.CA.Current.Certificate))
	ta.withoutSecrets(t)

	for path, want := range map[string]string{
		other:   "this client file's cluster CA does not verify the node's certificate, " + other + ": is the file another cluster's or from before a finished rotation of the cluster CA, then issue a new one with chalkctl client new --cluster lab; or does the address reach another cluster's node? (",
		refused: "the node does not accept this client file, " + refused + "; is it another cluster's, or from before a finished rotation of the cluster CA? Issue a new one with chalkctl client new --cluster lab (",
	} {
		for _, args := range [][]string{
			ta.args([]string{"status", "n1", "--client", path}, addr),
			{"status", "n1", "--client", path, "--address", addr},
			ta.args([]string{"logs", "n1", "--client", path}, addr),
		} {
			if err := ta.run(context.Background(), args); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", strings.Join(args, " "), err, want)
			}
		}
	}
	reader := ta.writeConfig(t, "alice", pki.RoleReader, time.Hour*24*365, time.Now())
	if err := ta.run(context.Background(), ta.args([]string{"status", "n1", "--client", reader}, addr)); err != nil {
		t.Errorf("status with the cluster's client file: %v", err)
	}
}

// A client file contains the name of its cluster. A command on another cluster refuses the file
// before it reaches a node, and says how to get one for the right cluster.
func TestClientFileNamesItsCluster(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, nil)
	addr := ta.startNode(t, s)
	edge := ta.writeConfigOf(t, secretstest.Cluster(t, "edge", time.Now()), "dave", pki.RoleReader, time.Hour, time.Now())
	ta.withoutSecrets(t)
	want := "the client file " + edge + " is of cluster edge, not lab; issue one of lab with chalkctl client new --cluster lab"
	if err := ta.run(context.Background(), ta.args([]string{"status", "n1", "--client", edge}, addr)); err == nil || err.Error() != want {
		t.Errorf("status with a client file of edge: %v, want %q", err, want)
	}
}

// A client file contains a private key, so a new directory for it is accessible only to its owner.
func TestConfigNewCreatesItsDirectoryPrivate(t *testing.T) {
	ta := newTestApp(t)
	dir := filepath.Join(ta.dir, "new", "chalkos")
	if err := ta.run(context.Background(), []string{"client", "new", "--name", "alice", "--role", "reader", "--out", filepath.Join(dir, "config")}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want mode 0700", d, info.Mode(), err)
		}
	}
}

// TestUnreachableAddressNamesItsSource proves that the error for an unreachable address says where
// the address comes from: --address, which has priority, or the cluster files.
func TestUnreachableAddressNamesItsSource(t *testing.T) {
	ta := newTestApp(t)
	writeFile(t, ta.fleetFile, strings.Replace(testFleetYAML, "address: 10.0.0.11", "address: "+unreachableAddress, 1))
	err := ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile})
	if err == nil || !strings.Contains(err.Error(), unreachableAddress+" (from the cluster files "+ta.fleetFile+")") {
		t.Errorf("an unreachable address of the cluster files: %v, want it named with them", err)
	}
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile, "--address", addr}); err != nil {
		t.Errorf("--address before the cluster files': %v", err)
	}
	err = ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile, "--address", unreachableAddress})
	if err == nil || !strings.Contains(err.Error(), unreachableAddress+" (from --address)") {
		t.Errorf("an unreachable --address: %v, want it named with --address", err)
	}
}

// The admin certificate that chalkctl issues itself from the secrets file has the name chalkctl and
// lasts at most an hour.
func TestAdminCertificateLastsOneRun(t *testing.T) {
	ta := newTestApp(t)
	c, err := secretCredentials(ta.secrets)
	if err != nil {
		t.Fatal(err)
	}
	cert := c.cert.Leaf
	if cert == nil {
		if cert, err = x509.ParseCertificate(c.cert.Certificate[0]); err != nil {
			t.Fatal(err)
		}
	}
	if cert.Subject.CommonName != "chalkctl" || time.Until(cert.NotAfter) > time.Hour {
		t.Errorf("the admin certificate is %s until %v, want chalkctl for an hour at most", cert.Subject, cert.NotAfter)
	}
}

// TestCredentialsRole proves that the secrets file grants admin and a client file grants the role
// in its certificate.
func TestCredentialsRole(t *testing.T) {
	ta := newTestApp(t)
	c, err := clientfile.New("alice", pki.RoleReader, ta.secrets.CA.Current.CertKey(), ta.secrets.CABundle(), ta.secrets.Cluster, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := (&credentials{secrets: &ta.secrets}).role(); got != pki.RoleAdmin {
		t.Errorf("the secrets file grants %q, want admin", got)
	}
	if got := (&credentials{config: &c}).role(); got != pki.RoleReader {
		t.Errorf("a reader's client file grants %q", got)
	}
}

// A command that reaches one node also accepts --address NODE=ADDR. It refuses a NODE that is not
// in the cluster.
func TestNamedAddressOfOneNode(t *testing.T) {
	ta := newTestApp(t)
	s, _ := installedNode(t, ta, []byte(`{}`))
	addr := ta.startNode(t, s)
	if err := ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile, "--address", "n1=" + addr}); err != nil {
		t.Errorf("--address n1=ADDR: %v", err)
	}
	err := ta.run(context.Background(), []string{"status", "n1", "--file", ta.fleetFile, "--address", "n9=" + addr})
	if err == nil || !strings.Contains(err.Error(), "has no node n9") {
		t.Errorf("--address n9=ADDR: %v, want the node refused", err)
	}
}
