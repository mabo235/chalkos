package e2e

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/lab"
	"github.com/chalkos-dev/chalkos/pkg/lab/labtest"
)

// chalkdEnv has the variables that tests with chalkd need in addition to the firmware and an image.
var chalkdEnv = []string{"CHALKLAB_CHALKCTL", "CHALKLAB_SECRETS", "CHALKLAB_FIXTURES"}

// node is a VM whose chalkd is reachable from the host.
type node = labtest.Node

// startNode boots a VM with a user-mode NIC. It adds a forward from a host port to chalkd to those
// of the configuration.
func startNode(t testing.TB, c lab.VMConfig) *node {
	t.Helper()
	port, err := lab.FreePort()
	if err != nil {
		t.Fatal(err)
	}
	c.Forwards = append([]lab.Forward{{Host: port, Guest: 50000}}, c.Forwards...)
	return &node{VM: bootVM(t, c), Addr: fmt.Sprintf("127.0.0.1:%d", port)}
}

// Short names for the node helpers of package labtest.
var (
	readSecrets            = labtest.ReadSecrets
	clientCertificate      = labtest.ClientCertificate
	issueClientCertificate = labtest.IssueClientCertificate
	chalkdInfo             = labtest.ChalkdInfo
	dialNode               = labtest.DialNode
	dialInstalled          = labtest.DialInstalled
	waitForNode            = labtest.WaitForNode
	installedNodeAnswers   = labtest.InstalledNodeAnswers
	info                   = labtest.Info
)

// waitForChalkd polls chalkd until it answers Info, and returns the answer. A node in maintenance
// mode answers once it has booted.
func waitForChalkd(t *testing.T, n *node, timeout time.Duration) *nodev1.InfoResponse {
	t.Helper()
	info, err := chalkdInfo(n, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// chalkctl runs the chalkctl binary for the node, or for the cluster if n is nil, with the test
// cluster's secrets and the named cluster files of the fixtures. With an empty name it passes no
// cluster files, for commands such as chalkctl client new.
func chalkctl(t *testing.T, n *node, fleetName string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return chalkctlContext(ctx, t, n, fleetName, args...)
}

// chalkctlContext is like chalkctl, but stops the command when ctx ends.
func chalkctlContext(ctx context.Context, t *testing.T, n *node, fleetName string, args ...string) (string, error) {
	t.Helper()
	fleet := ""
	if fleetName != "" {
		fleet = fleetPath(fleetName)
	}
	return labtest.ChalkctlAtContext(ctx, t, n, fleet, args...)
}

// chalkctlWith runs chalkctl for the node, or for the cluster if n is nil, with a client file.
// chalkctl refuses a client file together with a secrets file.
func chalkctlWith(t *testing.T, n *node, fleetName, config string, args ...string) (string, error) {
	t.Helper()
	args = append(args, "--file", fleetPath(fleetName), "--client", config)
	if n != nil {
		args = append(args, "--address", n.Addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Getenv("CHALKLAB_CHALKCTL"), args...)
	// Use a directory without a secrets file.
	cmd.Dir = t.TempDir()
	return runLogged(t, cmd)
}

// installInPlace waits for the node to boot into maintenance mode and installs it in place.
func installInPlace(t *testing.T, n *node, name string) {
	t.Helper()
	if err := install(t, n, name); err != nil {
		t.Fatal(err)
	}
}

// install is installInPlace for goroutines other than the test's. It only logs to t.
func install(t *testing.T, n *node, name string) error {
	return installFrom(t, n, name, "base")
}

// installFrom installs the node with its definition in the named cluster files of the fixtures.
func installFrom(t *testing.T, n *node, name, fleetName string) error {
	info, err := chalkdInfo(n, 5*time.Minute)
	if err != nil {
		return err
	}
	if info.Mode != nodev1.Mode_MODE_MAINTENANCE {
		return fmt.Errorf("node %s is in mode %v, want maintenance", name, info.Mode)
	}
	if _, err := chalkctl(t, n, fleetName, "install", name, "--insecure"); err != nil {
		return fmt.Errorf("install %s: %w", name, err)
	}
	return nil
}

var fingerprintRE = regexp.MustCompile(`certificate fingerprint ([0-9a-f]{64})`)

// refusesAnonymous returns nil once chalkd refuses a client without a certificate with TLS's
// "certificate required" alert. It retries on any other answer, which it returns after the timeout.
//
// In TLS 1.3 the client's handshake ends before chalkd checks for a certificate, so a call may only
// see a broken connection. This function therefore reads the alert on its own connection.
func refusesAnonymous(n *node, timeout time.Duration) error {
	return poll(timeout, 2*time.Second, func() error {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", n.Addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
		if err != nil {
			return err
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		if _, err = conn.Read(make([]byte, 1)); err == nil || !strings.Contains(err.Error(), "remote error: tls: certificate required") {
			return fmt.Errorf("chalkd at %s did not refuse a client without a certificate: %v", n.Addr, err)
		}
		return nil
	})
}
