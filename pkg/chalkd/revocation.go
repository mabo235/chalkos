package chalkd

import (
	"bytes"
	"crypto/x509"
	"fmt"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/trustlists"
)

// lists are a node's revocation list and retired names, both signed and decoded.
type lists struct {
	revocations, retired *nodev1.SignedList
	trustlists.Lists
}

// listsOf verifies both lists of a bundle against its cluster CAs and decodes them. A list may be
// missing from the bundle.
func listsOf(b *nodev1.TrustBundle, clusterCAs []*x509.Certificate) (lists, error) {
	l := lists{revocations: b.GetRevocations(), retired: b.GetRetired()}
	t := installstate.Trust(b)
	var err error
	l.Lists, err = trustlists.Verify(t.Revocations, t.Retired, clusterCAs)
	return l, err
}

// newer returns the higher version of each list. On a tie it takes l's, because the switch of a
// cluster CA signs the lists again without a new version.
//
// If two lists with the same version differ in more than their signatures, newer refuses them. The
// bundle then comes from a diverged copy of the secrets file, and accepting it could undo a
// revocation the node already has.
func (l lists) newer(held lists) (lists, error) {
	if err := diverged("revocations", l.revocations, held.revocations); err != nil {
		return lists{}, err
	}
	if err := diverged("retired", l.retired, held.retired); err != nil {
		return lists{}, err
	}
	if held.revocations.GetVersion() > l.revocations.GetVersion() {
		l.revocations, l.Lists.Revocations = held.revocations, held.Lists.Revocations
	}
	if held.retired.GetVersion() > l.retired.GetVersion() {
		l.retired, l.Lists.Retired = held.retired, held.Lists.Retired
	}
	return l, nil
}

// diverged refuses a list that has the same version as the node's but other contents.
func diverged(kind string, came, held *nodev1.SignedList) error {
	if came.GetVersion() != held.GetVersion() || bytes.Equal(came.GetList(), held.GetList()) {
		return nil
	}
	return fmt.Errorf("%s v%d: the bundle's list differs from the one the node holds at the same version; the secrets file is a diverged copy",
		kind, came.GetVersion())
}

// CheckRevoked refuses a peer certificate that the node's lists reject. That is one with a retired
// name, or one issued (see pki.IssuedAt) before the cutoff for its name. The name is the subject
// common name, for nodes as well as clients of the cluster CA.
func (n *NodeCertificate) CheckRevoked(cert *x509.Certificate) error {
	return n.trust.Load().Refuses(cert)
}

// Issuable refuses a name that must not get a certificate now. That is a retired name, or one whose
// cutoff is after now, because a certificate issued before the cutoff would be refused.
func (n *NodeCertificate) Issuable(name string, now time.Time) error {
	l := n.trust.Load().lists
	if l.IsRetired(name) {
		return fmt.Errorf("%s is retired (retired v%d); a replacement node needs a new name", name, l.retired.GetVersion())
	}
	if cutoff, ok := l.Cutoff(name); ok && cutoff.After(now) {
		return fmt.Errorf("%s's cutoff %s lies ahead; it is renewed after it", name, cutoff.UTC().Format(time.RFC3339))
	}
	return nil
}

// TrustState returns what the node trusts and refuses, for Status. It is nil if the node knows no
// cluster.
func (n *NodeCertificate) TrustState() *nodev1.TrustState {
	t := n.trust.Load()
	if t.cluster == "" {
		return nil
	}
	return &nodev1.TrustState{
		Cluster:            t.cluster,
		Generation:         t.generation,
		RevocationsVersion: t.revocations.GetVersion(),
		RetiredVersion:     t.retired.GetVersion(),
		// The first node issuer of the trust bundle is the one that issues.
		NodeIssuerFingerprint: pki.Fingerprint(t.nodeIssuers[0].Raw),
	}
}
