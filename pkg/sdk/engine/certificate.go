package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// Renewer issues node certificates for a run. The engine renews a node's certificate after the
// node's other steps, if it is within its renewal window. A Renewer is used when the cluster's
// flavor has no node issuer and cannot renew the certificates itself.
type Renewer interface {
	// Renew issues a new certificate and key for the node, as PEM. It refuses a node whose current
	// certificate is revoked. checked is the certificate the node presented for that check, or nil
	// if none was checked. If it is set, the run delivers the new key only to a node that presents
	// this certificate.
	Renew(ctx context.Context, node string) (cert, key []byte, checked *x509.Certificate, err error)
}

// NotRenewed is returned by a Renewer to leave a node's certificate unchanged. The run shows Reason
// as a warning and continues.
type NotRenewed struct{ Reason string }

func (e *NotRenewed) Error() string { return e.Reason }

// renewAfter renews the node's certificate once its steps are done. It skips a node left on trial,
// because chalkd then accepts no other delivery. If the node's state does not allow the new
// certificate, for example because it runs no config, this is a warning and the next run renews it.
func (e *Engine) renewAfter(ctx context.Context, n *node) error {
	e.mu.Lock()
	r := e.nodeRecord(n.name)
	onTrial := r != nil && r.State == Trial
	e.mu.Unlock()
	if onTrial {
		return nil
	}
	err := e.ensureCertificate(ctx, n)
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		if _, fenced := Fenced(err); !fenced {
			e.warn("%s: node certificate not renewed: %v; the next run renews it", n.name, err)
			return nil
		}
	}
	return err
}

// ensureCertificate gives the node a new certificate when the current one is due for renewal, two
// thirds into its lifetime (see pki.RenewAt). It uses the status that the plan read. It does
// nothing if there is no Renewer, if the Renewer returns NotRenewed, or if the status has no dates.
// A resume reads the status again, so a certificate that the interrupted run delivered is not
// issued twice.
func (e *Engine) ensureCertificate(ctx context.Context, n *node) error {
	if e.Renewer == nil {
		return nil
	}
	// Some plans do not read the node's status, for example a delivery to one node. Read it here
	// then.
	if n.status == nil {
		if err := e.call(ctx, n.name, flavor.Fetch(&n.status, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
			return conn.Status(ctx, &nodev1.StatusRequest{})
		})); err != nil {
			return err
		}
	}
	var cert *nodev1.CertificateStatus
	for _, c := range n.status.GetCertificates() {
		if c.GetName() == client.NameNode {
			cert = c
		}
	}
	if cert.GetNotBefore() == nil || cert.GetNotAfter() == nil {
		return nil
	}
	due := pki.RenewAt(&x509.Certificate{NotBefore: cert.GetNotBefore().AsTime(), NotAfter: cert.GetNotAfter().AsTime()})
	if time.Now().Before(due) {
		return nil
	}
	chain, key, checked, err := e.Renewer.Renew(ctx, n.name)
	if skip := (*NotRenewed)(nil); errors.As(err, &skip) {
		e.warn("%s", skip.Reason)
		return nil
	}
	if err != nil {
		return flavor.Named(n.name, err)
	}
	leaf, err := pki.ParseCertificate(chain)
	if err != nil {
		return flavor.Named(n.name, err)
	}
	// Keep what the last reboot expects. A resume uses it to see that the node already rebooted.
	// Without it, a failed renewal would make the resume reboot the node again.
	e.mu.Lock()
	state, expect := Pending, &Expect{}
	if r := e.nodeRecord(n.name); r != nil {
		state = r.State
		if r.Expect != nil {
			*expect = *r.Expect
		}
	}
	e.mu.Unlock()
	expect.Certificate = pki.Fingerprint(leaf.Raw)
	if err := e.dispatch(ctx, n, state, "ensure-certificate", expect); err != nil {
		return err
	}
	err = e.call(ctx, n.name, func(conn *client.Conn) error {
		// This call dials the node again by its name. It could reach another instance that the
		// cluster still trusts but that never passed the cutoff check. Every handshake for the new
		// key must therefore present the certificate that was checked.
		if checked != nil {
			if err := conn.PinPeer(checked); err != nil {
				return err
			}
		}
		_, err := conn.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{NodeCertificate: chain, NodeKey: key})
		return err
	})
	if _, fenced := Fenced(err); fenced {
		e.noteFenced(err)
	}
	if err != nil {
		return flavor.Named(n.name, err)
	}
	e.say("%s: renewed its node certificate, due since %s", n.name, due.UTC().Format(time.RFC3339))
	return nil
}
