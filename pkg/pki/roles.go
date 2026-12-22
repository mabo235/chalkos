package pki

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Role says what the holder of a certificate may call on a node.
type Role string

// The roles. Every certificate from the node issuer has RoleNode and no other role, whatever its
// Organization says.
const (
	RoleAdmin    Role = "admin"
	RoleOperator Role = "operator"
	RoleReader   Role = "reader"
	RoleNode     Role = "node"
)

// clientRoles are the roles a client certificate can grant through its Organization, from most to
// least privileged.
var clientRoles = []Role{RoleAdmin, RoleOperator, RoleReader}

// IssueClient issues a client certificate from the cluster CA. Its Organization grants role. It is
// valid for validity, but never longer than the CA.
func IssueClient(clusterCA CertKey, name string, role Role, validity time.Duration, now time.Time) (CertKey, error) {
	if !slices.Contains(clientRoles, role) {
		return CertKey{}, fmt.Errorf("unknown role %q", role)
	}
	if validity <= 0 {
		return CertKey{}, errors.New("a client certificate needs a validity")
	}
	template, err := newTemplate(name, []string{string(role)}, now, validity)
	if err != nil {
		return CertKey{}, err
	}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	return issue(clusterCA, template, now)
}

// RoleOf returns the most privileged client role in a certificate's Organization. ok is false if
// there is none.
func RoleOf(cert *x509.Certificate) (role Role, ok bool) {
	for _, r := range clientRoles {
		if slices.Contains(cert.Subject.Organization, string(r)) {
			return r, true
		}
	}
	return "", false
}

// ClientRole returns the role of a client, based on the chains with which its certificate verified.
//
// A certificate signed by a node issuer always gets the node role, whatever its Organization says.
// Control planes have the node issuer's key and must not be able to issue anything else.
//
// A certificate signed by a cluster CA gets the role in its Organization. This also holds if it
// verified through the cross certificate of its CA (see CrossSign), which is the only other CA a
// cluster CA signs.
func ClientRole(chains [][]*x509.Certificate) (role Role, ok bool) {
	if len(chains) == 0 {
		return "", false
	}
	for _, chain := range chains {
		if len(chain) < 2 {
			return "", false
		}
		if len(chain) > 2 && IsNodeIssuer(chain[1]) {
			return RoleNode, true
		}
	}
	return RoleOf(chains[0][0])
}

// Allows reports whether a client with the role may make a call that requires need. The node role
// is separate: it allows only calls that need it, and no other role allows those. If need is
// unknown, the result is false for every role.
func (r Role) Allows(need Role) bool {
	if r == RoleNode || need == RoleNode {
		return r == need
	}
	n := slices.Index(clientRoles, need)
	i := slices.Index(clientRoles, r)
	return n >= 0 && i >= 0 && i <= n
}

// VerifyClient verifies a client's certificate, presented[0], against roots at now. The other
// presented certificates are its intermediates. It returns the chains for ClientRole.
//
// A server must call this for every request and not rely on the chains TLS verified at the start of
// the connection. Otherwise a client would stay authorised on an open connection after its
// certificate expired or its root was removed.
func VerifyClient(presented []*x509.Certificate, roots *x509.CertPool, now time.Time) ([][]*x509.Certificate, error) {
	if len(presented) == 0 {
		return nil, errors.New("no client certificate")
	}
	if roots == nil {
		return nil, errors.New("no cluster CA is trusted")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range presented[1:] {
		intermediates.AddCert(cert)
	}
	return presented[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
}
