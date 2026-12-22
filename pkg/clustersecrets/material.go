package clustersecrets

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// MaterialType is a material's type, with the same values as in an image's declarations.
type MaterialType = materials.Type

// Material is a managed material of a cluster. During a rotation it can have a next value, and
// Accepted has old values that are still accepted besides the current one.
//
// Declaration is the digest of the declaration it was generated from. Without it, as in a file
// written by hand, changed generation parameters are never reported. Orphaned means that no image
// of the cluster declares the material any more.
type Material struct {
	Type    MaterialType `json:"type"`
	Current Value        `json:"current"`
	// Next is set in the accept phase of a rotation and becomes Current at the switch.
	Next        *Value  `json:"next,omitempty"`
	Accepted    []Value `json:"accepted,omitempty"`
	Declaration string  `json:"declaration,omitempty"`
	Orphaned    bool    `json:"orphaned,omitempty"`
}

// clone returns a copy of the material that shares no value with it.
func (m Material) clone() Material {
	m.Current = m.Current.clone()
	if m.Next != nil {
		next := m.Next.clone()
		m.Next = &next
	}
	accepted := make([]Value, 0, len(m.Accepted))
	for _, a := range m.Accepted {
		accepted = append(accepted, a.clone())
	}
	if m.Accepted != nil {
		m.Accepted = accepted
	}
	return m
}

// clone returns a copy of the value that shares no bytes with it.
func (v Value) clone() Value {
	v.Value = slices.Clone(v.Value)
	return v
}

// String describes the material's type and contents and never prints a key or a value.
func (m Material) String() string {
	orphaned := ""
	if m.Next != nil {
		orphaned = ", next: " + m.Next.String()
	}
	if m.Orphaned {
		orphaned += ", orphaned"
	}
	return fmt.Sprintf("clustersecrets.Material{type: %s, current: %v, accepted: %d%s}", m.Type, m.Current, len(m.Accepted), orphaned)
}

// GoString redacts like String.
func (m Material) GoString() string { return m.String() }

// Value is one value of a material. The type decides which fields are set:
//
//   - x509-ca: Certificate and Key, both PEM;
//   - signing-key: Key (PEM PKCS#8), or only PublicKey (PEM) in an accepted value;
//   - named-symmetric-key: Name and Key, the key's bytes in standard base64;
//   - random: Value.
type Value struct {
	Certificate string `json:"certificate,omitempty"`
	Key         string `json:"key,omitempty"`
	PublicKey   string `json:"publicKey,omitempty"`
	Name        string `json:"name,omitempty"`
	Value       []byte `json:"value,omitempty"`
}

// String describes which parts the value has and never prints a key or a value.
func (v Value) String() string {
	var held []string
	if v.Certificate != "" {
		held = append(held, "certificate: "+pki.CertKey{Certificate: v.Certificate}.String())
	}
	if v.Name != "" {
		held = append(held, "name: "+v.Name)
	}
	if v.Key != "" {
		held = append(held, "key: redacted")
	}
	if v.PublicKey != "" {
		held = append(held, "publicKey")
	}
	if len(v.Value) > 0 {
		held = append(held, fmt.Sprintf("value: %d bytes, redacted", len(v.Value)))
	}
	return "clustersecrets.Value{" + strings.Join(held, ", ") + "}"
}

// GoString redacts like String.
func (v Value) GoString() string { return v.String() }

// CertKey returns an x509-ca value as a pki.CertKey.
func (v Value) CertKey() pki.CertKey {
	return pki.CertKey{Certificate: v.Certificate, Key: v.Key}
}

// GenerateValue generates a value of the declared material at now.
func GenerateValue(m materials.Material, now time.Time) (Value, error) {
	switch m.Type {
	case materials.X509CA:
		lifetime, err := materials.ParseLifetime(m.Lifetime)
		if err != nil {
			return Value{}, err
		}
		var organizations []string
		commonName := ""
		if m.Subject != nil {
			commonName, organizations = m.Subject.CommonName, m.Subject.Organizations
		}
		// The cross certificate is a CA below a cross-signed CA.
		maxPathLen := 0
		if m.CrossSign {
			maxPathLen = 1
		}
		ca, err := pki.NewCAFor(commonName, organizations, maxPathLen, lifetime, now)
		return Value{Certificate: ca.Certificate, Key: ca.Key}, err
	case materials.SigningKey:
		key, err := newSigningKey(m.Algorithm)
		return Value{Key: key}, err
	case materials.NamedSymmetricKey:
		key := make([]byte, m.Bytes)
		if _, err := rand.Read(key); err != nil {
			return Value{}, err
		}
		return Value{Name: KeyName(m.NameTemplate, now), Key: base64.StdEncoding.EncodeToString(key)}, nil
	case materials.Random:
		v := make([]byte, m.Bytes)
		_, err := rand.Read(v)
		return Value{Value: v}, err
	}
	return Value{}, fmt.Errorf("unknown material type %q", m.Type)
}

// KeyName returns the name of a named-symmetric-key created at now. It replaces {time} in the
// template with the time in UTC, such as 20261204t093000z.
func KeyName(template string, now time.Time) string {
	return strings.ReplaceAll(template, "{time}", strings.ToLower(now.UTC().Format("20060102T150405Z")))
}

// newSigningKey creates a signing key for the algorithm and returns it as PEM PKCS#8.
func newSigningKey(algorithm string) (string, error) {
	var key any
	var err error
	switch algorithm {
	case "ecdsa-p256":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "ed25519":
		_, key, err = ed25519.GenerateKey(rand.Reader)
	case "rsa-3072":
		key, err = rsa.GenerateKey(rand.Reader, 3072)
	default:
		return "", fmt.Errorf("unknown signing-key algorithm %q", algorithm)
	}
	if err != nil {
		return "", err
	}
	return pki.EncodeKey(key)
}

// publicOf returns the part of a value that is kept when it is accepted besides another value. This
// is the certificate of an x509-ca, the public key of a signing-key, and all of a named key or a
// random value.
func publicOf(t MaterialType, v Value) (Value, error) {
	switch t {
	case materials.X509CA:
		return Value{Certificate: v.Certificate}, nil
	case materials.SigningKey:
		key, err := parsePrivateKey(v.Key)
		if err != nil {
			return Value{}, err
		}
		signer, ok := key.(crypto.Signer)
		if !ok {
			return Value{}, errors.New("the key cannot sign")
		}
		der, err := x509.MarshalPKIXPublicKey(signer.Public())
		if err != nil {
			return Value{}, err
		}
		return Value{PublicKey: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}, nil
	case materials.NamedSymmetricKey:
		return Value{Name: v.Name, Key: v.Key}, nil
	case materials.Random:
		return Value{Value: slices.Clone(v.Value)}, nil
	}
	return Value{}, fmt.Errorf("unknown material type %q", t)
}
