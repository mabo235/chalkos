package pki

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// clusterCAPrefix starts the common name of every cluster CA. The cluster and the month follow.
const clusterCAPrefix = "chalkos cluster CA "

// NewClusterCA creates a cluster's root CA. It is self-signed ECDSA P-256 and valid for ten years.
// It issues client certificates and the cluster's node issuer.
//
// Its path length is 2, so a node can also be verified through the cross certificate of the CA's
// successor (see CrossSign). The subject includes the cluster and the month of creation, so that
// log lines and refusals tell CAs apart.
func NewClusterCA(cluster string, now time.Time) (CertKey, error) {
	commonName, err := clusterSubject(clusterCAPrefix, cluster, now)
	if err != nil {
		return CertKey{}, fmt.Errorf("a cluster CA %w", err)
	}
	return newRootCA(commonName, 2, now)
}

// PathTooShortError is returned by CrossSign if the path length of the old CA is too short for a
// chain through the cross certificate.
type PathTooShortError struct {
	CA            string
	PathLen, Need int
}

func (e *PathTooShortError) Error() string {
	return fmt.Sprintf("the CA %s has a path length of %d, too short for a chain through a cross certificate, which needs %d", e.CA, e.PathLen, e.Need)
}

// CrossSign returns a cross certificate for next, a new CA, signed by old, the CA it replaces. It
// has the subject and key of next. A server that sends it after its own chain can then be verified
// by clients that trust only old.
//
// below is the number of CAs in such a chain under old, including the cross certificate. It is two
// for a cluster CA, because a node issuer issues the node certificates, and one for a material CA
// that issues leaves. If the path length of old allows fewer, CrossSign returns a
// *PathTooShortError.
func CrossSign(old CertKey, next string, below int, now time.Time) (string, error) {
	oldCert, _, err := old.Parse()
	if err != nil {
		return "", fmt.Errorf("the old CA: %w", err)
	}
	if oldCert.MaxPathLenZero || oldCert.MaxPathLen >= 0 && oldCert.MaxPathLen < below {
		return "", &PathTooShortError{CA: oldCert.Subject.CommonName, PathLen: max(oldCert.MaxPathLen, 0), Need: below}
	}
	nextCert, err := ParseOneCertificate(next)
	if err != nil {
		return "", fmt.Errorf("the new CA: %w", err)
	}
	if err := checkRoot(nextCert); err != nil {
		return "", fmt.Errorf("the new CA: %w", err)
	}
	template, err := newTemplate("", nil, now, CAValidity)
	if err != nil {
		return "", err
	}
	template.RawSubject, template.SubjectKeyId = nextCert.RawSubject, nextCert.SubjectKeyId
	// Go sets the authority key only if the issuer's name differs from the subject. Both CAs may have
	// the same name, and OpenSSL takes such a certificate without the key for a self-signed one.
	template.AuthorityKeyId = oldCert.SubjectKeyId
	template.IsCA, template.BasicConstraintsValid = true, true
	template.MaxPathLen, template.MaxPathLenZero = below-1, below == 1
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	der, err := issueFor(old, template, nextCert.PublicKey, now)
	if err != nil {
		return "", err
	}
	return EncodeCertificate(der), nil
}

// CheckCrossSigned checks that cross is a cross certificate for ca signed by signer. It must be a
// CA certificate with ca's subject and key.
func CheckCrossSigned(cross, ca, signer *x509.Certificate) error {
	switch {
	case !bytes.Equal(cross.RawSubject, ca.RawSubject) || !bytes.Equal(cross.RawSubjectPublicKeyInfo, ca.RawSubjectPublicKeyInfo):
		return fmt.Errorf("the cross certificate is not of the CA %s", ca.Subject.CommonName)
	case checkSigningCA(cross) != nil:
		return errors.New("the cross certificate is no CA certificate")
	case cross.CheckSignatureFrom(signer) != nil:
		return fmt.Errorf("the cross certificate is not signed by the CA %s", signer.Subject.CommonName)
	}
	return nil
}

// ClusterCACluster returns the cluster in the subject of a cluster CA. It is empty for any other
// subject.
func ClusterCACluster(cert *x509.Certificate) string {
	return subjectCluster(clusterCAPrefix, cert)
}

// clusterSubject returns the common name of a CA of the cluster: the prefix, the cluster and the
// month of now.
func clusterSubject(prefix, cluster string, now time.Time) (string, error) {
	if cluster == "" || strings.ContainsFunc(cluster, unicode.IsSpace) {
		return "", fmt.Errorf("names its cluster, a name without spaces; got %q", cluster)
	}
	return prefix + cluster + " " + now.UTC().Format("2006-01"), nil
}

// subjectCluster returns the cluster from a common name made by clusterSubject with this prefix. It
// is empty for any other subject.
func subjectCluster(prefix string, cert *x509.Certificate) string {
	rest, ok := strings.CutPrefix(cert.Subject.CommonName, prefix)
	if !ok {
		return ""
	}
	cluster, month, ok := strings.Cut(rest, " ")
	if !ok || cluster == "" {
		return ""
	}
	if _, err := time.Parse("2006-01", month); err != nil {
		return ""
	}
	return cluster
}
