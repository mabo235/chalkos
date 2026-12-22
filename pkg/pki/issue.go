// Package pki issues the certificates that chalkos nodes and clients authenticate with. It also
// checks, encodes and bundles certificates. Package clustersecrets handles the cluster secrets file
// they are issued from.
package pki

import (
	"cmp"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"
)

// How long the certificates chalkos issues are valid.
const (
	CAValidity         = 10 * 365 * 24 * time.Hour
	NodeIssuerValidity = 5 * 365 * 24 * time.Hour
	LeafValidity       = 365 * 24 * time.Hour
)

// clockSkew is how far certificates are backdated, so that a node whose clock is slightly behind
// accepts them.
const clockSkew = time.Hour

// CertKey is a certificate with its private key. Both are PEM-encoded, as they are stored.
type CertKey struct {
	Certificate string `json:"certificate"`
	Key         string `json:"key,omitempty"`
}

// String shows the certificate's subject and expiry, but not the key. Logging a CertKey, or a
// struct that contains one, therefore does not leak the key.
func (c CertKey) String() string {
	key := "none"
	if c.Key != "" {
		key = "redacted"
	}
	cert, err := ParseCertificate([]byte(c.Certificate))
	if err != nil {
		return fmt.Sprintf("pki.CertKey{certificate: invalid, key: %s}", key)
	}
	return fmt.Sprintf("pki.CertKey{subject: %s, notAfter: %s, key: %s}", cert.Subject, cert.NotAfter.UTC().Format(time.RFC3339), key)
}

// GoString redacts a CertKey like String.
func (c CertKey) GoString() string {
	return c.String()
}

// Parse decodes the certificate and the key, which must be ECDSA P-256 and belong to it.
func (c CertKey) Parse() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := ParseCertificate([]byte(c.Certificate))
	if err != nil {
		return nil, nil, err
	}
	key, err := ParseECKey(c.Key)
	if err != nil {
		return nil, nil, err
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, nil, errors.New("private key does not belong to the certificate")
	}
	return cert, key, nil
}

// NewCA creates a self-signed ECDSA P-256 CA that is valid for ten years and can issue only leaf
// certificates.
func NewCA(commonName string, now time.Time) (CertKey, error) {
	return newRootCA(commonName, 0, now)
}

// CAWarning is how long before its expiry a CA is reported: one year.
const CAWarning = 365 * 24 * time.Hour

// NodeIssuerWarning is how long before its expiry the node issuer is reported: 18 months. Node
// certificates never outlive the node issuer, so it must be replaced well before it expires.
const NodeIssuerWarning = 548 * 24 * time.Hour

// NewCAFor creates a self-signed ECDSA P-256 CA with the given subject and lifetime. maxPathLen is
// the maximum number of CAs below it. It is zero for a CA that issues only leaves.
func NewCAFor(commonName string, organizations []string, maxPathLen int, lifetime time.Duration, now time.Time) (CertKey, error) {
	return newCA(commonName, organizations, maxPathLen, lifetime, now)
}

func newRootCA(commonName string, maxPathLen int, now time.Time) (CertKey, error) {
	return newCA(commonName, nil, maxPathLen, CAValidity, now)
}

func newCA(commonName string, organizations []string, maxPathLen int, lifetime time.Duration, now time.Time) (CertKey, error) {
	template, err := newTemplate(commonName, organizations, now, lifetime)
	if err != nil {
		return CertKey{}, err
	}
	template.IsCA = true
	template.BasicConstraintsValid = true
	template.MaxPathLen = maxPathLen
	template.MaxPathLenZero = maxPathLen == 0
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	return selfSign(template)
}

// RenewAt returns when to renew a certificate: after two thirds of its lifetime. It divides before
// it multiplies, so that a lifetime of centuries does not overflow.
func RenewAt(cert *x509.Certificate) time.Time {
	d := cert.NotAfter.Sub(cert.NotBefore)
	return cert.NotBefore.Add(d/3*2 + d%3*2/3)
}

// IssuedAt returns when a certificate was issued. Revocation compares this time. Every chalkos
// issuer backdates NotBefore by exactly clockSkew, so NotBefore plus clockSkew is the signing time.
//
// There is one exception. If the signer's clock is behind and the CA is younger than its reading,
// NotBefore is that of the CA (see issueFor). IssuedAt is then later than the signer's clock
// reading, but never later than the actual signing.
func IssuedAt(cert *x509.Certificate) time.Time {
	return cert.NotBefore.Add(clockSkew)
}

// ClockSkew is how far every chalkos issuer backdates NotBefore.
const ClockSkew = clockSkew

// Leaf describes a certificate for IssueLeaf to issue.
type Leaf struct {
	CommonName   string
	Organization []string
	DNSNames     []string
	IPs          []net.IP
	// Server and Client select the extended key usages.
	Server, Client bool
	// Validity defaults to LeafValidity. The certificate never outlives the CA.
	Validity time.Duration
}

// IssueLeaf issues a certificate from ca with a new ECDSA P-256 key.
func IssueLeaf(ca CertKey, l Leaf, now time.Time) (CertKey, error) {
	if !l.Server && !l.Client {
		return CertKey{}, errors.New("a leaf certificate must allow server or client authentication")
	}
	template, err := newTemplate(l.CommonName, l.Organization, now, cmp.Or(l.Validity, LeafValidity))
	if err != nil {
		return CertKey{}, err
	}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	if l.Server {
		template.ExtKeyUsage = append(template.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	}
	if l.Client {
		template.ExtKeyUsage = append(template.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
	}
	template.DNSNames = l.DNSNames
	template.IPAddresses = l.IPs
	return issue(ca, template, now)
}

// SelfSigned creates the certificate chalkd serves in maintenance mode, before the node has one
// from the cluster CA. Clients pin it by its fingerprint.
func SelfSigned(name string, now time.Time) (CertKey, error) {
	template, err := newTemplate(name, nil, now, LeafValidity)
	if err != nil {
		return CertKey{}, err
	}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	return selfSign(template)
}

func newTemplate(commonName string, organization []string, now time.Time, validity time.Duration) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName, Organization: organization},
		NotBefore:    now.Add(-clockSkew),
		NotAfter:     now.Add(validity),
	}, nil
}

// withNewKey creates an ECDSA P-256 key and calls certify to get a PEM certificate for it. It
// returns both.
func withNewKey(certify func(key *ecdsa.PrivateKey) (string, error)) (CertKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return CertKey{}, err
	}
	cert, err := certify(key)
	if err != nil {
		return CertKey{}, err
	}
	keyPEM, err := EncodeKey(key)
	if err != nil {
		return CertKey{}, err
	}
	return CertKey{Certificate: cert, Key: keyPEM}, nil
}

func issue(ca CertKey, template *x509.Certificate, now time.Time) (CertKey, error) {
	return withNewKey(func(key *ecdsa.PrivateKey) (string, error) {
		der, err := issueFor(ca, template, &key.PublicKey, now)
		if err != nil {
			return "", err
		}
		return EncodeCertificate(der), nil
	})
}

// issueFor signs a certificate for pub with ca and returns it in DER. The certificate is never
// valid outside the CA's validity.
func issueFor(ca CertKey, template *x509.Certificate, pub crypto.PublicKey, now time.Time) ([]byte, error) {
	caCert, caKey, err := ca.Parse()
	if err != nil {
		return nil, fmt.Errorf("CA: %w", err)
	}
	if template.NotAfter.After(caCert.NotAfter) {
		template.NotAfter = caCert.NotAfter
	}
	// Backdating must not make a certificate start before its CA, because then it would not verify
	// at first.
	if template.NotBefore.Before(caCert.NotBefore) {
		template.NotBefore = caCert.NotBefore
	}
	// If the CA expired less than clockSkew ago, backdating would still leave a validity period,
	// but one that is already over.
	if !caCert.NotAfter.After(now) {
		return nil, fmt.Errorf("the CA expired %s", caCert.NotAfter.UTC().Format(time.RFC3339))
	}
	if !template.NotAfter.After(template.NotBefore) {
		return nil, fmt.Errorf("the certificate would never be valid: the CA is valid from %s until %s",
			caCert.NotBefore.UTC().Format(time.RFC3339), caCert.NotAfter.UTC().Format(time.RFC3339))
	}
	return x509.CreateCertificate(rand.Reader, template, caCert, pub, caKey)
}

// selfSign creates a new key and signs template with it.
func selfSign(template *x509.Certificate) (CertKey, error) {
	return withNewKey(func(key *ecdsa.PrivateKey) (string, error) {
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		if err != nil {
			return "", err
		}
		return EncodeCertificate(der), nil
	})
}
