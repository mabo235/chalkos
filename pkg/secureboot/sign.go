package secureboot

import (
	"bytes"
	"fmt"

	pecoff "github.com/foxboron/go-uefi/authenticode"
)

// LoadSigner reads a Secure Boot key that signs images, such as db, from PEM files. The key at
// keyPath is PKCS #8 or PKCS #1 and must belong to the certificate at certPath.
func LoadSigner(keyPath, certPath string) (KeyPair, error) {
	return loadPair(keyPath, certPath, true)
}

// Sign signs a PE image, such as a UKI or a boot loader, for Secure Boot. Like sbsign it appends an
// Authenticode signature of the image's SHA-256 digest, which includes the certificate. It first
// pads the image with zeros to a multiple of eight bytes, also like sbsign, so that the certificate
// table after it is aligned.
func Sign(image []byte, signer KeyPair) ([]byte, error) {
	image = append(bytes.Clone(image), make([]byte, (8-len(image)%8)%8)...)
	pe, err := pecoff.Parse(bytes.NewReader(image))
	if err != nil {
		return nil, fmt.Errorf("read the PE image: %w", err)
	}
	if _, err := pe.Sign(signer.Key, signer.Cert); err != nil {
		return nil, err
	}
	return pe.Bytes(), nil
}
