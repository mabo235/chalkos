package runsetup

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Renews reports whether a run should renew the cluster's node certificates from the node issuer in
// Secrets.
//
// This needs Secrets, and the cluster files for the names in a certificate. It also must not be the
// flavor's own job: a cluster renews its certificates itself if an image shares nodeIssuer with its
// key, as Kubernetes does with its control planes. If an image's contract cannot be read, Renews
// returns false.
func (s *Setup) Renews() bool {
	if s.Secrets == nil || s.Cluster.Partial() {
		return false
	}
	for _, name := range s.Cluster.NodeNames() {
		ct, err := s.Cluster.ImageContract(name)
		if err != nil {
			return false
		}
		d, err := ct.Declarations()
		if err != nil {
			return false
		}
		if d != nil && slices.ContainsFunc(d.Shares, func(sh materials.Share) bool { return slices.Contains(sh.Key, materials.NodeIssuer) }) {
			return false
		}
	}
	return true
}

// Renewer issues node certificates from the node issuer in its Setup's Secrets. A run uses it to
// renew the certificates in their renewal window, but only if Setup.Renews returns true. Without
// Secrets, Renew refuses every node.
type Renewer struct {
	Setup *Setup
	// IgnoreRevoked skips the renewal for a revoked node, for runs that reach revoked nodes on
	// purpose. Without it, the renewal of such a node fails.
	IgnoreRevoked bool
}

var _ engine.Renewer = Renewer{}

// Renew issues a new certificate for the node. It refuses a node whose current certificate was
// issued before its name's cutoff, so that a revoked node never gets a certificate that passes the
// cutoff. With IgnoreRevoked, it skips the renewal instead.
//
// The check uses the certificate that the node authenticates with. The dates in its status could be
// forged by a revoked node. Renew returns the checked certificate, or nil if the name has no
// cutoff.
func (r Renewer) Renew(ctx context.Context, node string) (cert, key []byte, checked *x509.Certificate, err error) {
	s := r.Setup
	if s.Secrets == nil {
		return nil, nil, nil, fmt.Errorf("%s: no secrets store holds the node issuer its certificate is issued from", node)
	}
	names, err := s.Cluster.CertNames(node)
	if err != nil {
		return nil, nil, nil, err
	}
	if cutoff, ok := s.Secrets.CutoffOf(node); ok {
		if err := s.Nodes.Call(ctx, node, func(conn *client.Conn) error {
			checked, err = authenticated(ctx, conn)
			return err
		}); err != nil {
			return nil, nil, nil, err
		}
		issued := pki.IssuedAt(checked)
		if issued.Before(cutoff) && r.IgnoreRevoked {
			return nil, nil, nil, &engine.NotRenewed{Reason: node + " is revoked; its certificate is not renewed (--ignore-revoked)"}
		}
		if issued.Before(cutoff) {
			return nil, nil, nil, fmt.Errorf("%s is revoked: its certificate was issued %s, before the cutoff %s; a run renews no revoked node's certificate",
				node, issued.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
		}
	}
	now := time.Now()
	if err := sdk.IssuableName(*s.Secrets, node, now); err != nil {
		return nil, nil, nil, err
	}
	issued, err := pki.IssueNode(s.Secrets.NodeIssuer.Current.CertKey(), names, now)
	if err != nil {
		return nil, nil, nil, err
	}
	return []byte(issued.Certificate), []byte(issued.Key), checked, nil
}

// authenticated returns the certificate that the node on conn authenticates with. It makes a call
// first, because the TLS handshake only happens then.
func authenticated(ctx context.Context, conn *client.Conn) (*x509.Certificate, error) {
	if _, err := conn.Info(ctx, &nodev1.InfoRequest{}); err != nil {
		return nil, err
	}
	return conn.PeerCertificates()[0], nil
}

// RenewNode issues a new certificate for the node from the node issuer in Secrets, and delivers it
// under the token in ctx. It refuses a revoked node and a retired name, as Renewer does. It returns
// the new certificate.
//
// The delivery dials the node anew. If the name has a cutoff, the delivery only goes to a node that
// presents the certificate that was checked, so that no other machine gets the new key.
func (s *Setup) RenewNode(ctx context.Context, node string) (*x509.Certificate, error) {
	cert, key, checked, err := Renewer{Setup: s}.Renew(ctx, node)
	if err != nil {
		return nil, err
	}
	leaf, err := pki.ParseCertificate(cert)
	if err != nil {
		return nil, err
	}
	err = s.Nodes.Call(ctx, node, func(conn *client.Conn) error {
		if checked != nil {
			if err := conn.PinPeer(checked); err != nil {
				return err
			}
		}
		_, err := DeliverNodeCertificate(ctx, conn, node, cert, key)
		return err
	})
	return leaf, err
}

// DeliverNodeCertificate sends the node on conn a new node certificate and its key, both PEM.
func DeliverNodeCertificate(ctx context.Context, conn *client.Conn, node string, cert, key []byte) (*nodev1.ApplyConfigResponse, error) {
	resp, err := conn.ApplyConfig(client.Unbounded(ctx), &nodev1.ApplyConfigRequest{NodeCertificate: cert, NodeKey: key})
	if err != nil {
		return nil, &flavor.NodeError{Node: node, Err: fmt.Errorf("deliver the node certificate of %s: %w", node, err), Named: true}
	}
	return resp, nil
}
