package rotation

import (
	"context"
	"errors"
	"fmt"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// caRotations runs the rotations of the cluster CA and the node issuer. Every node takes part in
// them, whatever its flavor. ApplyConfig delivers them.
type caRotations struct{}

var _ rotations = caRotations{}

func (caRotations) CheckStart(context.Context, *Run) error { return nil }

// Converge brings the nodes to the current phase:
//   - accept and finish: every node gets the trust bundle of the secrets, with the cluster CAs and node
//     issuers. While one of them rotates, the bundle has its old and its new value.
//   - switch: the nodes that hold the node issuer get the new one. When the cluster CA rotates, that is
//     the same node issuer, signed anew by the new CA.
//   - refresh: every node gets a certificate of the node issuer.
//
// Nodes can join the rotation late. In refresh and finish, a node that still holds another node
// issuer first gets the new one, so that it stops issuing from the old one. In finish, a node
// without a certificate of the new node issuer first gets one, before the trust drops the old node
// issuer.
func (caRotations) Converge(ctx context.Context, r *Run) ([]NodeWait, error) {
	rot := r.Rotation()
	if rot.Phase == clustersecrets.PhaseSwitch {
		return switchNodeIssuer(ctx, r)
	}
	if rot.Phase == clustersecrets.PhaseRefresh || rot.Phase == clustersecrets.PhaseFinish {
		if waits, err := lateNodeIssuerHolders(ctx, r); err != nil || len(waits) > 0 {
			return waits, err
		}
	}
	switch {
	case rot.Phase == clustersecrets.PhaseRefresh:
		return refreshNodeCertificates(ctx, r)
	case rot.Phase == clustersecrets.PhaseFinish:
		if waits, err := refreshLateNodeCertificates(ctx, r); err != nil || len(waits) > 0 {
			return waits, err
		}
	}
	return trustBundles(ctx, r)
}

func (caRotations) Complete(context.Context, *Run) error { return nil }

// FinishGuards delays the finish of a cluster CA rotation until every client certificate of the old
// CA has expired. That is the longest certificate lifetime in the secrets plus the tolerated clock
// skew, counted from the switch, because clients are issued from the new CA after that. From the
// refresh to the finish, nodes serve the new CA's cross certificate, so clients that only trust the
// old CA can still verify them. The node issuer's rotation has no guards.
func (caRotations) FinishGuards(_ context.Context, r *Run, _ bool) ([]Guard, error) {
	if !r.Target().IsCA() {
		return nil, nil
	}
	s := r.Secrets()
	lifetime := s.CutoffLifetime()
	// A host whose clock runs ahead may issue a client certificate just before the switch. It then
	// expires later by that difference. pki.ClockSkew is the difference chalkos tolerates, and
	// every issuer backdates its certificates by it.
	until := r.Rotation().Switched.Add(lifetime + pki.ClockSkew)
	if !time.Now().Before(until) {
		return nil, nil
	}
	return []Guard{{Kind: GuardTime, Name: "clientCertificates", Until: until, Overridable: true,
		Reason: fmt.Sprintf("the finish waits until %s, when the last client certificate of the old cluster CA expires (longest certificate lifetime %s)", until.UTC().Format(time.RFC3339), lifetime)}}, nil
}

// Finished returns advice about client files: they contain the CAs a client trusts, and the finish
// of the cluster CA's rotation cannot update them.
func (caRotations) Finished(t clustersecrets.Target) (string, string) {
	if t.IsNodeIssuer() {
		return "every node serves a certificate of the new node issuer and accepts node peers of it alone", ""
	}
	return "every node trusts the new value alone", "Client files issued before the switch whose certificates have not expired, as after a finish forced before then, are refused now; those issued during the rotation still trust the old cluster CA besides the new one when they verify the nodes, so whoever holds the old CA's key could pose as a node to them. After a leak of the old CA's key, issue them again."
}

// trustBundles makes every node trust the cluster CAs and the node issuers of the secrets.
func trustBundles(ctx context.Context, r *Run) ([]NodeWait, error) {
	s := r.Secrets()
	bundle, err := sdk.TrustBundleOf(s)
	if err != nil {
		return nil, err
	}
	// In the node issuer's finish, the nodes stop trusting the old node issuer. The secrets still
	// accept it until the rotation ends, so the driver can still reach a node that missed the
	// refresh.
	if rot := r.Rotation(); rot.Target == clustersecrets.TargetNodeIssuer && rot.Phase == clustersecrets.PhaseFinish {
		bundle.NodeIssuer = []byte(s.NodeIssuer.Current.Certificate)
	}
	cas, err := pki.Fingerprints(string(bundle.ClusterCa))
	if err != nil {
		return nil, err
	}
	issuers, err := pki.Fingerprints(string(bundle.NodeIssuer))
	if err != nil {
		return nil, err
	}
	return r.Converge(ctx, r.names(), Convergence{
		What: "to trust the cluster CAs and node issuers",
		Done: "%s trusts the " + strs.Count(len(cas), "cluster CA") + " and the " + strs.Count(len(issuers), "node issuer") + " of the secrets",
		Deliver: func(ctx context.Context, name string) error {
			return r.Deliver(ctx, name, &nodev1.ApplyConfigRequest{Trust: bundle})
		},
		Check: func(_ context.Context, name string, st *nodev1.StatusResponse) error {
			if err := Trusts(st, client.NameClusterCA, cas, ""); err != nil {
				return err
			}
			return Trusts(st, client.NameNodeIssuer, issuers, "")
		},
	}), nil
}

// NoNodeIssuerHolders is the line that the node issuer's switch reports, indented, when no node
// holds the node issuer, as on a cluster without Kubernetes. A client may replace it to explain how
// it issues node certificates itself.
const NoNodeIssuerHolders = "no node renews node certificates itself; nothing to deliver"

// switchNodeIssuer delivers the new node issuer to the nodes that hold the node issuer.
func switchNodeIssuer(ctx context.Context, r *Run) ([]NodeWait, error) {
	holders := r.NodeIssuerHolders()
	if len(holders) == 0 {
		r.SayOnce("  %s", NoNodeIssuerHolders)
		return nil, nil
	}
	c, err := nodeIssuerHeld(r)
	if err != nil {
		return nil, err
	}
	c.Done = "%s renews node certificates with the new node issuer"
	return r.Converge(ctx, holders, c), nil
}

// lateNodeIssuerHolders runs in the phases after the switch. It delivers the new node issuer to
// nodes that still hold another one, such as a control plane that joined since, and reports each of
// them. It stays silent about the other nodes, as the switch already reported them.
func lateNodeIssuerHolders(ctx context.Context, r *Run) ([]NodeWait, error) {
	c, err := nodeIssuerHeld(r)
	if err != nil {
		return nil, err
	}
	c.Deliver = func(ctx context.Context, name string) error {
		r.SayOnce("  %s does not renew node certificates with the new node issuer yet; sending it the node issuer", name)
		return r.DeliverMaterials(ctx, name)
	}
	return r.Converge(ctx, r.NodeIssuerHolders(), c), nil
}

// nodeIssuerOf returns the current node issuer of the secrets and its fingerprint.
func (r *Run) nodeIssuerOf(string) (pki.CertKey, string, error) {
	ca := r.Secrets().NodeIssuer.Current.CertKey()
	fp, err := FingerprintOf(ca.Certificate)
	return ca, fp, err
}

// nodeIssuerHeld is the Convergence of a node that has to hold the new node issuer. The node gets
// it with its materials. Done and Already are left empty for the caller to set.
func nodeIssuerHeld(r *Run) (Convergence, error) {
	return Convergence{
		What:    "to hold the new node issuer",
		Deliver: r.DeliverMaterials,
		Check: func(_ context.Context, name string, st *nodev1.StatusResponse) error {
			_, nodeIssuer, err := r.nodeIssuerOf(name)
			if err != nil {
				return err
			}
			if c := heldNodeIssuer(st); c == nil || c.Fingerprint != nodeIssuer {
				return errors.New("holds another node issuer")
			}
			// A unit that is granted the material node presents a certificate of the node issuer.
			// It keeps using the old issuer's certificate until it restarts.
			units, err := r.unitsGranted(name, []string{materials.NodeIssuer, materials.Node})
			if err != nil {
				return err
			}
			return UnitsRestarted(name, st, units)
		},
	}, nil
}

// heldNodeIssuer returns the certificate of the node issuer that the node holds. It is the material
// nodeIssuer that chalkd reports, or else the node issuer that a flavor reports. The result is nil
// without either.
func heldNodeIssuer(st *nodev1.StatusResponse) *nodev1.CertificateStatus {
	if c := CertificateOf(st, "material "+materials.NodeIssuer); c != nil {
		return c
	}
	return CertificateOf(st, client.NameNodeIssuer)
}

// refreshNodeCertificates gives every node a certificate of the new node issuer, unless it already
// serves one.
func refreshNodeCertificates(ctx context.Context, r *Run) ([]NodeWait, error) {
	c, err := nodeCertificates(r)
	if err != nil {
		return nil, err
	}
	c.Done = "%s serves a certificate of the new node issuer"
	c.Already = "%s serves a certificate of the new node issuer already"
	return r.Converge(ctx, r.names(), c), nil
}

// refreshLateNodeCertificates runs in the node issuer's finish. It gives a certificate of the new
// node issuer to nodes that do not serve one, such as a node added since the refresh, and reports
// each of them. It stays silent about the other nodes, as the refresh already reported them.
func refreshLateNodeCertificates(ctx context.Context, r *Run) ([]NodeWait, error) {
	c, err := nodeCertificates(r)
	if err != nil {
		return nil, err
	}
	deliver := c.Deliver
	c.Deliver = func(ctx context.Context, name string) error {
		r.SayOnce("  %s does not serve a certificate of the new node issuer yet; sending it one", name)
		return deliver(ctx, name)
	}
	return r.Converge(ctx, r.names(), c), nil
}

// nodeCertificates is the Convergence of a node that has to serve a certificate of the new node
// issuer. Done and Already are left empty for the caller to set.
func nodeCertificates(r *Run) (Convergence, error) {
	return Convergence{
		What: "to serve a certificate of the new node issuer",
		Deliver: func(ctx context.Context, name string) error {
			n, err := r.node(name)
			if err != nil {
				return err
			}
			ca, _, err := r.nodeIssuerOf(name)
			if err != nil {
				return err
			}
			cert, err := pki.IssueNode(ca, sdk.NodeNames(name, n.Documents), time.Now())
			if err != nil {
				return err
			}
			return r.Deliver(ctx, name, &nodev1.ApplyConfigRequest{NodeCertificate: []byte(cert.Certificate), NodeKey: []byte(cert.Key)})
		},
		Check: func(_ context.Context, name string, st *nodev1.StatusResponse) error {
			_, nodeIssuer, err := r.nodeIssuerOf(name)
			if err != nil {
				return err
			}
			return IssuedBy(st, client.NameNode, nodeIssuer)
		},
	}, nil
}
