package chalkctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// newBootstrapCA returns a Bootstrap CA with the given name.
func newBootstrapCA(t *testing.T, name string) pki.CertKey {
	t.Helper()
	ca, err := pki.NewCA(name, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// writeBootstrapClient writes a bootstrap client of ca to path in the format of chalkbuild
// bootstrap-ca client: the certificate and its key in one file.
func writeBootstrapClient(t *testing.T, ca pki.CertKey, name, path string) {
	t.Helper()
	ck, err := pki.IssueClient(ca, name, pki.RoleAdmin, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, ck.Certificate+ck.Key)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// nameBootstrapClients adds the files to spec.bootstrapClients of the Cluster in the test's cluster
// files.
func (ta *testApp) nameBootstrapClients(t *testing.T, paths ...string) {
	t.Helper()
	data, err := os.ReadFile(ta.fleetFile)
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]string, len(paths))
	for i, p := range paths {
		entries[i] = "{file: {path: " + p + "}}"
	}
	spec := "spec:\n  bootstrapClients: [" + strings.Join(entries, ", ") + "]\n"
	writeFile(t, ta.fleetFile, strings.Replace(string(data), "spec:\n", spec, 1))
}

// maintenanceNodeOf serves a node in maintenance mode whose image has the Bootstrap CA ca. It sets
// installed when the node is installed in place.
func maintenanceNodeOf(t *testing.T, ca pki.CertKey, installed *bool) string {
	t.Helper()
	s := sdktest.Maintenance()
	// A host without disks, for the disks command.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.Host = storage.Host{SysRoot: filepath.Join(root, "sys"), UdevRoot: filepath.Join(root, "udev"), DevRoot: filepath.Join(root, "dev")}
	s.InPlace = func(context.Context, install.Request, []byte) error { *installed = true; return nil }
	return sdktest.Serve(t, s, ca, pki.CertKey{}, "", nil).Addr
}

// TestInstallPresentsTheClusterBootstrapClient installs a node whose image has its own Bootstrap
// CA. The Cluster lists two bootstrap clients, and install presents the one of that CA and says so.
func TestInstallPresentsTheClusterBootstrapClient(t *testing.T) {
	ta := newTestApp(t)
	bootstrap := newBootstrapCA(t, "acme bootstrap 2027")
	writeBootstrapClient(t, newBootstrapCA(t, "acme bootstrap 2037"), "next-installer", filepath.Join(ta.dir, "bootstrap", "next-installer.pem"))
	writeBootstrapClient(t, bootstrap, "prod-installer", filepath.Join(ta.dir, "bootstrap", "prod-installer.pem"))
	ta.nameBootstrapClients(t, "bootstrap/next-installer.pem", "bootstrap/prod-installer.pem")
	var installed bool
	addr := maintenanceNodeOf(t, bootstrap, &installed)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr)); err != nil {
		t.Fatalf("%v\n%s", err, ta.stderr)
	}
	if !installed {
		t.Error("the node was not installed")
	}
	want := "chalkctl: n1 accepts installers of the Bootstrap CA acme bootstrap 2027: presenting the bootstrap client prod-installer (bootstrap/prod-installer.pem)\n"
	if got := ta.stderr.String(); strings.Count(got, want) != 1 {
		t.Errorf("stderr = %q, want %q once", got, want)
	}
}

// TestInstallPresentsABootstrapClientOfTheFlag proves that install also uses the client given with
// --bootstrap-client, in addition to the Cluster's.
func TestInstallPresentsABootstrapClientOfTheFlag(t *testing.T) {
	ta := newTestApp(t)
	bootstrap := newBootstrapCA(t, "acme bootstrap 2027")
	path := filepath.Join(t.TempDir(), "lab-installer.pem")
	writeBootstrapClient(t, bootstrap, "lab-installer", path)
	var installed bool
	addr := maintenanceNodeOf(t, bootstrap, &installed)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure", "--bootstrap-client", path}, addr)); err != nil {
		t.Fatalf("%v\n%s", err, ta.stderr)
	}
	if want := "presenting the bootstrap client lab-installer (" + path + ")"; !installed || !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("installed %v, stderr %q, want %q", installed, ta.stderr, want)
	}
}

// TestInstallWithTheClusterCAAsBootstrapCA proves that install presents the admin certificate, and
// says so, when the image's Bootstrap CA is the cluster CA.
func TestInstallWithTheClusterCAAsBootstrapCA(t *testing.T) {
	ta := newTestApp(t)
	var installed bool
	addr := maintenanceNodeOf(t, ta.secrets.CA.Current.CertKey(), &installed)
	if err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr)); err != nil {
		t.Fatalf("%v\n%s", err, ta.stderr)
	}
	if want := "presenting chalkctl's admin certificate of the secrets file\n"; !installed || !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("installed %v, stderr %q, want %q", installed, ta.stderr, want)
	}
}

// TestInstallRefusedByAnotherBootstrapCA proves that the error names the node's Bootstrap CA and
// says where to put a client of it when chalkctl has no certificate from that CA.
func TestInstallRefusedByAnotherBootstrapCA(t *testing.T) {
	ta := newTestApp(t)
	writeBootstrapClient(t, newBootstrapCA(t, "acme bootstrap 2027"), "prod-installer", filepath.Join(ta.dir, "prod-installer.pem"))
	ta.nameBootstrapClients(t, "prod-installer.pem")
	var installed bool
	addr := maintenanceNodeOf(t, newBootstrapCA(t, "acme bootstrap 2037"), &installed)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr))
	if !errors.Is(err, sdk.ErrBootstrapRefused) || !strings.Contains(err.Error(), "acme bootstrap 2037") || !strings.Contains(err.Error(), "add a client of the node's Bootstrap CA to the Cluster's spec.bootstrapClients, or pass it with --bootstrap-client") {
		t.Errorf("err = %v, want the node's Bootstrap CA and the remedy named", err)
	}
	if installed {
		t.Error("the node was installed")
	}
}

// TestBootstrapClientFileRefused proves that the error names a bootstrap client file without a
// certificate and key.
func TestBootstrapClientFileRefused(t *testing.T) {
	ta := newTestApp(t)
	writeFile(t, filepath.Join(ta.dir, "broken.pem"), "nothing")
	ta.nameBootstrapClients(t, "broken.pem")
	var installed bool
	addr := maintenanceNodeOf(t, newBootstrapCA(t, "acme bootstrap 2027"), &installed)
	err := ta.run(context.Background(), ta.args([]string{"install", "n1", "--insecure"}, addr))
	if err == nil || !strings.Contains(err.Error(), "Cluster lab: spec.bootstrapClients: the bootstrap client broken.pem") {
		t.Errorf("err = %v, want the file named", err)
	}
}

// TestRebootInMaintenancePresentsTheBootstrapClient proves that commands with --insecure reach a
// node in maintenance mode with the Cluster's bootstrap client.
func TestRebootInMaintenancePresentsTheBootstrapClient(t *testing.T) {
	ta := newTestApp(t)
	bootstrap := newBootstrapCA(t, "acme bootstrap 2027")
	writeBootstrapClient(t, bootstrap, "prod-installer", filepath.Join(ta.dir, "prod-installer.pem"))
	ta.nameBootstrapClients(t, "prod-installer.pem")
	var installed bool
	addr := maintenanceNodeOf(t, bootstrap, &installed)
	if err := ta.run(context.Background(), ta.args([]string{"node", "reboot", "n1", "--insecure"}, addr)); err != nil {
		t.Fatalf("%v\n%s", err, ta.stderr)
	}
	if want := "chalkctl: n1 accepts installers of the Bootstrap CA acme bootstrap 2027: presenting the bootstrap client prod-installer (prod-installer.pem)\n"; !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("stderr %q, want %q", ta.stderr, want)
	}
}

// TestDisksAtAnAddressPresentsTheBootstrapClient lists the disks of a machine that is not in any
// cluster files yet, using only --bootstrap-client.
func TestDisksAtAnAddressPresentsTheBootstrapClient(t *testing.T) {
	ta := newTestApp(t)
	bootstrap := newBootstrapCA(t, "acme bootstrap 2027")
	path := filepath.Join(ta.dir, "prod-installer.pem")
	writeBootstrapClient(t, bootstrap, "prod-installer", path)
	var installed bool
	addr := maintenanceNodeOf(t, bootstrap, &installed)
	err := ta.app.run(context.Background(), []string{"disks", "--address", addr, "--insecure", "--bootstrap-client", path})
	if err != nil {
		t.Fatal(err)
	}
	if want := "chalkctl: " + addr + " accepts installers of the Bootstrap CA acme bootstrap 2027: presenting the bootstrap client prod-installer (" + path + ")\n"; !strings.Contains(ta.stderr.String(), want) {
		t.Errorf("err %v, stderr %q, want %q", err, ta.stderr, want)
	}
}
