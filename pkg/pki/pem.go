package pki

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// ParseCertificate decodes one PEM certificate.
func ParseCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

// FirstCertificate decodes the first certificate in PEM data. It skips other blocks, such as the
// key in a kubelet's certificate file.
func FirstCertificate(data []byte) (*x509.Certificate, error) {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return nil, errors.New("no PEM certificate")
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
	}
}

// Fingerprint returns the SHA-256 of a DER certificate in lower-case hex.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// NormalizeFingerprint returns a fingerprint in the format of Fingerprint. It accepts an optional
// "sha256:" prefix, and the colons, spaces and upper-case letters that tools print.
func NormalizeFingerprint(fp string) string {
	fp = strings.ToLower(strings.TrimSpace(fp))
	fp = strings.TrimPrefix(fp, "sha256:")
	return strings.NewReplacer(":", "", " ", "").Replace(fp)
}

// EncodeKey encodes a private key as PKCS #8 PEM, the format in which chalkos stores keys.
func EncodeKey(key crypto.PrivateKey) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), nil
}

// ParseECKey decodes an ECDSA P-256 private key in PKCS #8 PEM. chalkos creates no other kind of
// key.
func ParseECKey(data string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(data))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("no PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("the private key is not ECDSA P-256")
	}
	return key, nil
}

// ServiceAccountPublicKey returns the PEM public key of a PEM private service-account key.
func ServiceAccountPublicKey(private string) (string, error) {
	key, err := ParseECKey(private)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// parsePublicKey decodes an ECDSA P-256 public key in PEM, such as that of a service account.
func parsePublicKey(data string) (*ecdsa.PublicKey, error) {
	block, rest := pem.Decode([]byte(data))
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("not one PEM public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("the public key is not ECDSA P-256")
	}
	return key, nil
}

// PublicKeyFingerprint returns the SHA-256 of a PEM public key in DER form.
func PublicKeyFingerprint(data string) (string, error) {
	key, err := parsePublicKey(data)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", err
	}
	return Fingerprint(der), nil
}

// ValidateCA checks that a certificate and key form a CA that may sign certificates. The field must
// contain exactly one PEM certificate.
func ValidateCA(ca CertKey) error {
	if _, err := ParseOneCertificate(ca.Certificate); err != nil {
		return err
	}
	cert, _, err := ca.Parse()
	if err != nil {
		return err
	}
	return checkSigningCA(cert)
}

// checkSigningCA checks that cert is a CA certificate that may sign certificates.
func checkSigningCA(cert *x509.Certificate) error {
	if !cert.IsCA || !cert.BasicConstraintsValid {
		return errors.New("not a CA certificate")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("the CA certificate lacks the certificate signing key usage")
	}
	return nil
}

// checkRoot checks that cert is a self-signed CA certificate that may sign certificates, and not a
// node issuer. If a node issuer were trusted as a root, the certificates that control planes issue
// would verify as client certificates of the cluster CA.
func checkRoot(cert *x509.Certificate) error {
	if err := checkSigningCA(cert); err != nil {
		return err
	}
	if IsNodeIssuer(cert) || cert.CheckSignatureFrom(cert) != nil {
		return errors.New("not a self-signed root CA")
	}
	return nil
}

// ParseOneCertificate decodes PEM data that must contain exactly one certificate.
func ParseOneCertificate(certificate string) (*x509.Certificate, error) {
	certs, err := ParseBundle(certificate)
	if err != nil {
		return nil, err
	}
	if len(certs) != 1 {
		return nil, errors.New("not one certificate")
	}
	return certs[0], nil
}

// ValidateRoot checks a PEM certificate without its key. It must be a single self-signed CA
// certificate that may sign certificates, and not a node issuer.
func ValidateRoot(certificate string) error {
	cert, err := ParseOneCertificate(certificate)
	if err != nil {
		return err
	}
	return checkRoot(cert)
}

// NamedCA is a CA with a name for error messages.
type NamedCA struct {
	Name string
	CA   CertKey
}

// RequireDistinctCAs checks that no two CAs share a public key. The CAs grant different
// access: an etcd CA that is also the Kubernetes CA would give every certificate the Kubernetes
// CA issues full access to etcd.
func RequireDistinctCAs(cas ...NamedCA) error {
	keys := make([][]byte, len(cas))
	for i, ca := range cas {
		cert, err := ParseCertificate([]byte(ca.CA.Certificate))
		if err != nil {
			return fmt.Errorf("%s: %w", ca.Name, err)
		}
		keys[i] = cert.RawSubjectPublicKeyInfo
		for j := range i {
			if bytes.Equal(keys[j], keys[i]) {
				return fmt.Errorf("%s and %s share a key; every CA needs its own", cas[j].Name, ca.Name)
			}
		}
	}
	return nil
}

// A bundle is one or more PEM certificates in one file. While a CA rotates, nodes trust all of
// them. The CA that issues now comes first, then the ones that are still trusted.

// ParseBundle decodes every certificate of a bundle. It allows nothing but certificates and
// whitespace, so a key that ended up in a bundle by mistake is never passed on.
func ParseBundle(bundle string) ([]*x509.Certificate, error) {
	blocks, ok := pemBlocks([]byte(bundle))
	var certs []*x509.Certificate
	for _, block := range blocks {
		if block.Type != "CERTIFICATE" {
			// Do not print the block, because it may be a key.
			return nil, fmt.Errorf("the bundle holds a %s block where certificates are expected", blockType(block.Type))
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	if !ok {
		return nil, errors.New("the bundle holds data that is not PEM")
	}
	if len(certs) == 0 {
		return nil, errors.New("no PEM certificate")
	}
	return certs, nil
}

// pemBlocks decodes the PEM blocks of data in order. ok is false if data contains anything but
// blocks and whitespace. pem.Decode alone would silently skip text before a block and blocks it
// cannot decode.
func pemBlocks(data []byte) (blocks []*pem.Block, ok bool) {
	rest := data
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 {
			return blocks, true
		}
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return blocks, false
		}
		block, r := pem.Decode(rest)
		if block == nil || bytes.Count(rest[:len(rest)-len(r)], []byte("-----BEGIN ")) != 1 {
			return blocks, false
		}
		blocks = append(blocks, block)
		rest = r
	}
}

// blockType returns the type of a PEM block for an error message. It never returns anything that
// may be secret.
func blockType(t string) string {
	if strings.Contains(t, "PRIVATE KEY") {
		return "private key"
	}
	return fmt.Sprintf("%q", t)
}

// BundlePool parses a bundle into a pool of roots.
func BundlePool(bundle string) (*x509.CertPool, error) {
	certs, err := ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool, nil
}

// Bundle joins PEM certificates and bundles into one bundle, in the given order and without
// duplicates. An argument with anything but PEM blocks is kept as it is, so that ParseBundle
// refuses the result.
func Bundle(certs ...string) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, c := range certs {
		blocks, ok := pemBlocks([]byte(c))
		if !ok {
			b.WriteString(strings.TrimSpace(c) + "\n")
			continue
		}
		for _, block := range blocks {
			encoded := string(pem.EncodeToMemory(block))
			if !seen[encoded] {
				seen[encoded] = true
				b.WriteString(encoded)
			}
		}
	}
	return b.String()
}

// Fingerprints returns the fingerprints of the certificates of a bundle, in order.
func Fingerprints(bundle string) ([]string, error) {
	certs, err := ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	fps := make([]string, len(certs))
	for i, cert := range certs {
		fps[i] = Fingerprint(cert.Raw)
	}
	return fps, nil
}

// ParseCABundle decodes a bundle of CA certificates that may sign certificates, such as an image's
// bootstrap CAs. They need not be self-signed. Anything else in the bundle is refused.
func ParseCABundle(bundle string) ([]*x509.Certificate, error) {
	certs, err := ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	for i, cert := range certs {
		if err := checkSigningCA(cert); err != nil {
			return nil, fmt.Errorf("certificate %d of the bundle, %s: %w", i+1, cert.Subject.CommonName, err)
		}
	}
	return certs, nil
}

// ValidateClusterCABundle applies the checks of ValidateRoot to every certificate of a bundle of
// cluster CAs and returns the certificates.
func ValidateClusterCABundle(bundle string) ([]*x509.Certificate, error) {
	certs, err := ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	for i, cert := range certs {
		if err := checkRoot(cert); err != nil {
			return nil, fmt.Errorf("certificate %d of the bundle, %s: %w", i+1, cert.Subject.CommonName, err)
		}
	}
	return certs, nil
}

// EncodeCertificate encodes a DER certificate as PEM.
func EncodeCertificate(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
