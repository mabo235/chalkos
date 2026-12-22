package pki

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
)

// errListSignature is the error for a list that no trusted cluster CA signed.
var errListSignature = errors.New("the list's signature does not verify under any trusted cluster CA")

// SignList signs a revocation or retired list with the cluster CA's key. The signature is ECDSA
// P-256 over the SHA-256 of the list's bytes, ASN.1 encoded. Nodes verify it with the cluster CAs
// they trust, so only someone with the secrets file can create a list.
func SignList(clusterCA CertKey, list []byte) ([]byte, error) {
	_, key, err := clusterCA.Parse()
	if err != nil {
		return nil, fmt.Errorf("sign list: %w", err)
	}
	digest := sha256.Sum256(list)
	return key.Sign(rand.Reader, digest[:], nil)
}

// VerifyList checks a list's signature. It is enough if one of the cluster CAs made it, because two
// are trusted during a cluster CA rotation.
func VerifyList(clusterCAs []*x509.Certificate, list, signature []byte) error {
	for _, ca := range clusterCAs {
		if ca.CheckSignature(x509.ECDSAWithSHA256, list, signature) == nil {
			return nil
		}
	}
	return errListSignature
}
