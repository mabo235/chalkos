package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"
)

// nodeIssuerUsages are the only extended key usages of the node issuer. Chain verification requires
// every certificate of the chain to allow the requested usage. Certificates from the node issuer
// therefore verify only for TLS servers and clients.
var nodeIssuerUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}

// nodeIssuerPrefix starts the common name of every node issuer. The cluster and the month follow.
const nodeIssuerPrefix = "chalkos node issuer "

// NewNodeIssuer creates a cluster's node issuer. This is an intermediate CA, signed by the cluster
// CA, that issues the certificates of the cluster's nodes. It cannot issue other CAs. It is valid
// for five years, but never longer than the cluster CA. The subject includes the cluster and the
// month of creation, so that log lines tell node issuers apart.
func NewNodeIssuer(clusterCA CertKey, cluster string, now time.Time) (CertKey, error) {
	commonName, err := clusterSubject(nodeIssuerPrefix, cluster, now)
	if err != nil {
		return CertKey{}, fmt.Errorf("a node issuer %w", err)
	}
	template, err := nodeIssuerTemplate(commonName, now)
	if err != nil {
		return CertKey{}, err
	}
	return issue(clusterCA, template, now)
}

func nodeIssuerTemplate(commonName string, now time.Time) (*x509.Certificate, error) {
	template, err := newTemplate(commonName, nil, now, NodeIssuerValidity)
	if err != nil {
		return nil, err
	}
	template.IsCA = true
	template.BasicConstraintsValid = true
	template.MaxPathLenZero = true
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	template.ExtKeyUsage = nodeIssuerUsages
	return template, nil
}

// ResignNodeIssuer returns the node issuer signed by another cluster CA. Its subject and key stay
// the same, so the certificates it issued also verify under the new cluster CA.
func ResignNodeIssuer(clusterCA, nodeIssuer CertKey, now time.Time) (CertKey, error) {
	cert, key, err := nodeIssuer.Parse()
	if err != nil {
		return CertKey{}, fmt.Errorf("node issuer: %w", err)
	}
	if !IsNodeIssuer(cert) {
		return CertKey{}, errors.New("not a node issuer")
	}
	template, err := nodeIssuerTemplate(cert.Subject.CommonName, now)
	if err != nil {
		return CertKey{}, err
	}
	der, err := issueFor(clusterCA, template, &key.PublicKey, now)
	if err != nil {
		return CertKey{}, err
	}
	return CertKey{Certificate: EncodeCertificate(der), Key: nodeIssuer.Key}, nil
}

// NodeIssuerCluster returns the cluster in the subject of a node issuer. It is empty for any other
// subject.
func NodeIssuerCluster(cert *x509.Certificate) string {
	return subjectCluster(nodeIssuerPrefix, cert)
}

// IsNodeIssuer reports whether cert is a node issuer: a CA that cannot issue other CAs and is
// limited to TLS servers and clients.
func IsNodeIssuer(cert *x509.Certificate) bool {
	return cert.IsCA && cert.BasicConstraintsValid && cert.MaxPathLenZero && cert.MaxPathLen == 0 &&
		slices.Equal(cert.ExtKeyUsage, nodeIssuerUsages) && len(cert.UnknownExtKeyUsage) == 0
}

// NodeNames are the names in a node certificate. CommonName is the node's name, which chalkctl
// verifies. The others are the host names and addresses the node is reached at.
type NodeNames struct {
	CommonName string
	DNSNames   []string
	IPs        []net.IP
}

// NamesOf returns the names in a node certificate.
func NamesOf(cert *x509.Certificate) NodeNames {
	return NodeNames{CommonName: cert.Subject.CommonName, DNSNames: cert.DNSNames, IPs: cert.IPAddresses}
}

// Equal reports whether both have the same names in the same order.
func (n NodeNames) Equal(o NodeNames) bool {
	return n.CommonName == o.CommonName && slices.Equal(n.DNSNames, o.DNSNames) &&
		slices.EqualFunc(n.IPs, o.IPs, func(a, b net.IP) bool { return a.Equal(b) })
}

// IssueNode issues a node certificate with a new key from the node issuer. It is valid for TLS
// servers and clients, because chalkd serves it and also presents it to renew it. Certificate is
// the chain chalkd presents: the node certificate, then the node issuer's.
func IssueNode(nodeIssuer CertKey, names NodeNames, now time.Time) (CertKey, error) {
	return withNewKey(func(key *ecdsa.PrivateKey) (string, error) {
		return SignNode(nodeIssuer, names, &key.PublicKey, now)
	})
}

// SignNode issues a node certificate for pub and returns the same chain as IssueNode. The private
// key stays on the node. SignNode refuses a CA that is not a node issuer, because only a chain
// through the node issuer makes a certificate a node's.
func SignNode(nodeIssuer CertKey, names NodeNames, pub crypto.PublicKey, now time.Time) (string, error) {
	caCert, err := ParseCertificate([]byte(nodeIssuer.Certificate))
	if err != nil {
		return "", fmt.Errorf("node issuer: %w", err)
	}
	if !IsNodeIssuer(caCert) {
		return "", errors.New("node certificates are issued by the node issuer only")
	}
	if names.CommonName == "" {
		return "", errors.New("a node certificate needs the node's name")
	}
	template, err := newTemplate(names.CommonName, []string{string(RoleNode)}, now, LeafValidity)
	if err != nil {
		return "", err
	}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	template.DNSNames = names.DNSNames
	template.IPAddresses = names.IPs
	der, err := issueFor(nodeIssuer, template, pub, now)
	if err != nil {
		return "", err
	}
	return EncodeCertificate(der) + nodeIssuer.Certificate, nil
}

// NodeCredential is a node certificate with a verified chain.
type NodeCredential struct {
	// Leaf is the node certificate. TLS has it together with the node issuer's certificate and the
	// key.
	Leaf *x509.Certificate
	TLS  tls.Certificate
}

// VerifyNode checks a node certificate, given as a PEM chain and its key. The chain must lead
// through a node issuer to a cluster CA of the bundle clusterCA, and be valid for TLS servers and
// clients at the time at. If at is zero, dates are not checked. Errors never contain the key.
func VerifyNode(chain, key, clusterCA string, at time.Time) (NodeCredential, error) {
	pair, err := tls.X509KeyPair([]byte(chain), []byte(key))
	if err != nil {
		return NodeCredential{}, fmt.Errorf("the node certificate and its key: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return NodeCredential{}, err
	}
	pair.Leaf = leaf
	if len(pair.Certificate) != 2 {
		return NodeCredential{}, fmt.Errorf("the node certificate's chain holds %d certificates, want it and the node issuer's", len(pair.Certificate))
	}
	nodeIssuer, err := x509.ParseCertificate(pair.Certificate[1])
	if err != nil {
		return NodeCredential{}, err
	}
	clusterCAs, err := ParseBundle(clusterCA)
	if err != nil {
		return NodeCredential{}, fmt.Errorf("the cluster CA: %w", err)
	}
	if !IsNodeIssuer(nodeIssuer) {
		return NodeCredential{}, errors.New("the node certificate's issuer is not a node issuer")
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	for _, root := range clusterCAs {
		roots.AddCert(root)
	}
	intermediates.AddCert(nodeIssuer)
	if at.IsZero() {
		at = leaf.NotBefore
	}
	// A leaf that the cluster CA signed itself would verify without the node issuer after it. Only
	// the node issuer's signature makes it a node certificate, so every chain must go through that
	// node issuer.
	if err := leaf.CheckSignatureFrom(nodeIssuer); err != nil {
		return NodeCredential{}, errors.New("the node certificate is not signed by the node issuer that follows it")
	}
	for _, usage := range nodeIssuerUsages {
		chains, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: at})
		if err != nil {
			return NodeCredential{}, fmt.Errorf("the node certificate does not verify against the cluster CA: %w", err)
		}
		for _, chain := range chains {
			if len(chain) != 3 || !chain[1].Equal(nodeIssuer) || !slices.ContainsFunc(clusterCAs, chain[2].Equal) {
				return NodeCredential{}, errors.New("the node certificate does not chain through its node issuer to the cluster CA")
			}
		}
	}
	return NodeCredential{Leaf: leaf, TLS: pair}, nil
}

// NodeFile encodes a verified node certificate as the PEM file that a node stores: the chain, then
// the key. It encodes the parsed certificates and key again and does not reuse the received bytes.
// Those may lack a final newline or contain other blocks, which would break the joined file. Before
// returning the file, NodeFile loads it and checks everything except the dates.
func NodeFile(cred NodeCredential, clusterCA string) ([]byte, error) {
	var file []byte
	for _, der := range cred.TLS.Certificate {
		file = append(file, EncodeCertificate(der)...)
	}
	key, err := EncodeKey(cred.TLS.PrivateKey)
	if err != nil {
		return nil, errors.New("encode the node certificate's key")
	}
	file = append(file, key...)
	loaded, err := VerifyNode(string(file), string(file), clusterCA, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("the encoded node certificate: %w", err)
	}
	if !loaded.Leaf.Equal(cred.Leaf) {
		return nil, errors.New("the encoded node certificate is not the one verified")
	}
	return file, nil
}

// ValidateNodeIssuer checks that nodeIssuer is a node issuer with its key, and that a cluster CA of
// the bundle clusterCA issued it and was allowed to. Dates are not checked, because an expired node
// issuer is replaced, not refused.
func ValidateNodeIssuer(nodeIssuer CertKey, clusterCA string) error {
	if err := ValidateCA(nodeIssuer); err != nil {
		return err
	}
	return VerifyNodeIssuer(nodeIssuer.Certificate, clusterCA)
}

// VerifyNodeIssuer checks the certificate of a node issuer, without its key, against a bundle of
// cluster CAs.
func VerifyNodeIssuer(nodeIssuer, clusterCA string) error {
	cert, err := ParseCertificate([]byte(nodeIssuer))
	if err != nil {
		return err
	}
	roots, err := ParseBundle(clusterCA)
	if err != nil {
		return fmt.Errorf("the cluster CA: %w", err)
	}
	if !IsNodeIssuer(cert) {
		return errors.New("not a node issuer: it must be a CA for TLS servers and clients that issues no CA")
	}
	pool := x509.NewCertPool()
	issuers := 0
	for _, root := range roots {
		// A root that may issue only leaves would make every node certificate's chain fail.
		if !root.MaxPathLenZero {
			pool.AddCert(root)
			issuers++
		}
	}
	if issuers == 0 {
		return errors.New("the cluster CA issues no intermediate CA, so it cannot have a node issuer")
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: nodeIssuerUsages, CurrentTime: cert.NotBefore}); err != nil {
		return fmt.Errorf("does not verify against the cluster CA: %w", err)
	}
	return nil
}
