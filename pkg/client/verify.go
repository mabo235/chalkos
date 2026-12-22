package client

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Verifier checks the certificate a node presents. It is made by ByFingerprint, AnyCertificate,
// ByCA, NodeOfCluster, ByCAOfCluster or ByCAIgnoringValidity.
type Verifier interface {
	// check returns an error if the Verifier lacks what it needs to verify a node.
	check() error
	// verify checks the node's chain, which starts with its own certificate. fp is that
	// certificate's fingerprint.
	verify(chain []*x509.Certificate, fp string) error
}

// ByFingerprint accepts only the certificate with this SHA-256 fingerprint. It is used for a node
// in maintenance mode, whose certificate is self-signed.
func ByFingerprint(fp string) Verifier {
	return fingerprint(pki.NormalizeFingerprint(fp))
}

type fingerprint string

func (f fingerprint) check() error {
	if f == "" {
		return errors.New("verifying the node by its fingerprint needs the fingerprint")
	}
	return nil
}

func (f fingerprint) verify(_ []*x509.Certificate, fp string) error {
	if fp != string(f) {
		return fmt.Errorf("the node's certificate has the fingerprint %s, not %s", fp, f)
	}
	return nil
}

// AnyCertificate accepts any certificate. Conn.Fingerprint reports what the node presented.
func AnyCertificate() Verifier {
	return anyCertificate{}
}

type anyCertificate struct{}

func (anyCertificate) check() error { return nil }

func (anyCertificate) verify([]*x509.Certificate, string) error { return nil }

// ByCA verifies an installed node's certificate. It must chain to the CA and be valid for name,
// because the CA issues the certificates of all nodes.
func ByCA(ca *x509.CertPool, name string) Verifier {
	return byCA{ca: ca, name: name}
}

// NodeOfCluster accepts any node of a cluster, whatever its name. A node uses it to reach a control
// plane at an address that belongs to no single node, such as a VIP. The peer's chain must lead to
// a cluster CA in roots through one of the node issuers. Node issuers are compared by their keys,
// because a rotation of the cluster CA signs the node issuer again with the same key.
func NodeOfCluster(roots *x509.CertPool, nodeIssuers []*x509.Certificate) Verifier {
	return byCA{ca: roots, anyNode: true, nodeIssuers: nodeIssuers, ofCluster: true}
}

// ByCAOfCluster is like ByCA, but one of the cluster's node issuers must also have issued the
// node's certificate. This is a second safeguard, because each cluster already has its own cluster
// CA. With ignoreValidity it ignores expiry like ByCAIgnoringValidity.
func ByCAOfCluster(ca *x509.CertPool, name, cluster string, nodeIssuers []*x509.Certificate, ignoreValidity bool) Verifier {
	return byCA{ca: ca, name: name, cluster: cluster, nodeIssuers: nodeIssuers, ofCluster: true, ignoreValidity: ignoreValidity}
}

// ByCAIgnoringValidity is like ByCA, but checks validity at the start of the node certificate's
// lifetime. This allows delivering a new certificate to a node whose certificate has expired. Do
// not use it for anything else.
func ByCAIgnoringValidity(ca *x509.CertPool, name string) Verifier {
	return byCA{ca: ca, name: name, ignoreValidity: true}
}

type byCA struct {
	ca             *x509.CertPool
	name           string
	anyNode        bool
	ignoreValidity bool
	// nodeIssuers are the cluster's node issuers. If ofCluster is set, one of them must have issued
	// the node's certificate.
	nodeIssuers []*x509.Certificate
	ofCluster   bool
	cluster     string
}

func (v byCA) check() error {
	switch {
	case v.ca == nil:
		return errors.New("verifying the node by the CA needs the CA")
	case v.name == "" && !v.anyNode:
		return errors.New("verifying the node by the CA needs the node's name")
	case v.ofCluster && len(v.nodeIssuers) == 0:
		return errors.New("verifying a node of the cluster needs the cluster's node issuers")
	}
	return nil
}

func (v byCA) verify(chain []*x509.Certificate, _ string) error {
	leaf := chain[0]
	intermediates := x509.NewCertPool()
	for _, cert := range chain[1:] {
		intermediates.AddCert(cert)
	}
	opts := x509.VerifyOptions{Roots: v.ca, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if v.ignoreValidity {
		// Each CA was valid when it issued a certificate, so this time suits the whole chain.
		opts.CurrentTime = leaf.NotBefore
	}
	// Verify the chain before the name. x509 would check the name first. In this order an
	// x509.HostnameError always means a node of the CA with another name, never an unknown node.
	chains, err := leaf.Verify(opts)
	if err != nil {
		return err
	}
	if v.name != "" {
		if err := leaf.VerifyHostname(v.name); err != nil {
			return err
		}
	}
	if role, _ := pki.ClientRole(chains); v.anyNode && role != pki.RoleNode {
		return errors.New("the peer's certificate is not a node certificate")
	}
	if v.ofCluster {
		for _, c := range chains {
			if !slices.ContainsFunc(v.nodeIssuers, func(ca *x509.Certificate) bool {
				return bytes.Equal(ca.RawSubjectPublicKeyInfo, c[1].RawSubjectPublicKeyInfo)
			}) {
				if v.cluster == "" {
					return fmt.Errorf("the peer's certificate is from %s, not a node issuer of the node's cluster", c[1].Subject.CommonName)
				}
				return fmt.Errorf("node %s presents a certificate from %s, but it is a node of cluster %s, whose node issuer is %s",
					c[0].Subject.CommonName, c[1].Subject.CommonName, v.cluster, v.nodeIssuers[0].Subject.CommonName)
			}
		}
	}
	return nil
}
