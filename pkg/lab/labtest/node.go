package labtest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// ReadSecrets reads the secrets file CHALKLAB_SECRETS. Test secrets are plain JSON.
func ReadSecrets() (clustersecrets.Secrets, error) {
	data, err := os.ReadFile(os.Getenv("CHALKLAB_SECRETS"))
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	return clustersecrets.Read(data, nil)
}

// ClientCertificate issues a client certificate with the role from the cluster CA in
// CHALKLAB_SECRETS. It is valid for an hour. The test fails if this is not possible.
func ClientCertificate(t testing.TB, role pki.Role) *tls.Certificate {
	t.Helper()
	cert, err := IssueClientCertificate(role)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// IssueClientCertificate is like ClientCertificate for use outside the test's goroutine.
func IssueClientCertificate(role pki.Role) (*tls.Certificate, error) {
	s, err := ReadSecrets()
	if err != nil {
		return nil, err
	}
	ck, err := pki.IssueClient(s.CA.Current.CertKey(), string(role), role, time.Hour, time.Now())
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair([]byte(ck.Certificate), []byte(ck.Key))
	if err != nil {
		return nil, err
	}
	return &pair, nil
}

// DialNode connects to the installed node name with the client certificate. It verifies the node by
// its name and the cluster CA in CHALKLAB_SECRETS. The test fails if it cannot connect.
func DialNode(t testing.TB, n *Node, name string, cert *tls.Certificate) *client.Conn {
	t.Helper()
	c, err := DialInstalled(n, name, cert)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// DialInstalled is like DialNode for use outside the test's goroutine.
func DialInstalled(n *Node, name string, cert *tls.Certificate) (*client.Conn, error) {
	s, err := ReadSecrets()
	if err != nil {
		return nil, err
	}
	ca, err := pki.ParseCertificate([]byte(s.CA.Current.Certificate))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return client.Dial(n.Addr, client.Options{Verify: client.ByCA(pool, name), Certificate: cert})
}

// ChalkdInfo polls the node's chalkd until it answers Info and returns the answer. It does not
// verify the node's certificate, so it also works in maintenance mode. It gives up after timeout.
func ChalkdInfo(n *Node, timeout time.Duration) (*nodev1.InfoResponse, error) {
	cert, err := IssueClientCertificate(pki.RoleAdmin)
	if err != nil {
		return nil, err
	}
	c, err := client.Dial(n.Addr, client.Options{Verify: client.AnyCertificate(), Certificate: cert})
	if err != nil {
		return nil, err
	}
	var info *nodev1.InfoResponse
	err = Poll(timeout, 2*time.Second, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := c.Info(ctx, &nodev1.InfoRequest{})
		if err != nil {
			return err
		}
		info = resp
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("chalkd at %s did not answer: %w", n.Addr, err)
	}
	return info, nil
}

// WaitForNode waits until the installed node name answers with its node certificate. The test fails
// if this takes longer than two minutes.
func WaitForNode(t testing.TB, n *Node, name string) {
	t.Helper()
	if err := InstalledNodeAnswers(n, name); err != nil {
		t.Fatal(err)
	}
}

// InstalledNodeAnswers is like WaitForNode for use outside the test's goroutine.
func InstalledNodeAnswers(n *Node, name string) error {
	cert, err := IssueClientCertificate(pki.RoleAdmin)
	if err != nil {
		return err
	}
	c, err := DialInstalled(n, name, cert)
	if err != nil {
		return err
	}
	if err := Poll(2*time.Minute, 2*time.Second, func() error { return Info(c) }); err != nil {
		return fmt.Errorf("the installed node %s did not answer: %w", name, err)
	}
	return nil
}

// Info calls Info on the node with a timeout of 30 seconds.
func Info(c *client.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := c.Info(ctx, &nodev1.InfoRequest{})
	return err
}

// ChalkctlAt is like Chalkctl but adds the secrets file CHALKLAB_SECRETS and, unless file is empty,
// the cluster files at file. The command is for the node n at its address, or for the cluster if n
// is nil.
func ChalkctlAt(t testing.TB, n *Node, file string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return ChalkctlAtContext(ctx, t, n, file, args...)
}

// ChalkctlAtContext is like ChalkctlAt but also ends with ctx.
func ChalkctlAtContext(ctx context.Context, t testing.TB, n *Node, file string, args ...string) (string, error) {
	t.Helper()
	if file != "" {
		args = append(args, "--file", file)
	}
	args = append(args, "--secrets", os.Getenv("CHALKLAB_SECRETS"))
	if n != nil {
		args = append(args, "--address", n.Addr)
	}
	return RunLogged(t, exec.CommandContext(ctx, os.Getenv("CHALKLAB_CHALKCTL"), args...))
}
