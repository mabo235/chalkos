package secureboot

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// KeyPair is a Secure Boot key and its self-signed certificate.
type KeyPair struct {
	Cert *x509.Certificate
	Key  *rsa.PrivateKey
}

// Keys are the Secure Boot keys of a machine's owner: the platform key PK, the key exchange key KEK
// and the db key, which signs images. Owner is the GUID that marks their entries in the firmware's
// signature lists.
type Keys struct {
	PK, KEK, DB KeyPair
	Owner       [16]byte
}

// keyFiles are the file names of the keys in a key directory, without .key and .crt. They are the
// same as the names of the firmware's variables.
var keyFiles = []string{"PK", "KEK", "db"}

// ownerFile is the file in a key directory with the owner GUID.
const ownerFile = "owner.txt"

// NewKeys creates the keys PK, KEK and db in dir. It creates dir if needed. An existing dir must be
// empty. Only the owner can access dir afterwards.
//
//   - The keys are in <file>.key and only their owner can read them. They are RSA 2048 keys,
//     because firmware often supports no others.
//   - The self-signed SHA-256 certificates are in <file>.crt and valid for 20 years. Their names
//     are "<name> Secure Boot PK", "... KEK" and "... db".
//   - owner.txt has a random GUID, the owner of the enrolled entries.
//
// If NewKeys fails, it removes the files it wrote.
func NewKeys(dir, name string) (err error) {
	if err := os.Mkdir(dir, 0o700); errors.Is(err, fs.ErrExist) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("%s is not empty", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			for _, file := range keyFiles {
				os.Remove(filepath.Join(dir, file+".key"))
				os.Remove(filepath.Join(dir, file+".crt"))
			}
		}
	}()
	now := time.Now()
	for _, file := range keyFiles {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return err
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		if err != nil {
			return err
		}
		tmpl := &x509.Certificate{
			SerialNumber:          serial,
			Subject:               pkix.Name{CommonName: name + " Secure Boot " + file},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.AddDate(20, 0, 0),
			KeyUsage:              x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			return err
		}
		keyPEM, err := pki.EncodeKey(key)
		if err != nil {
			return err
		}
		if err := atomicfile.WriteNew(filepath.Join(dir, file+".key"), []byte(keyPEM), 0o600); err != nil {
			return err
		}
		if err := atomicfile.WriteNew(filepath.Join(dir, file+".crt"), []byte(pki.EncodeCertificate(der)), 0o644); err != nil {
			return err
		}
	}
	owner, err := NewGUID()
	if err != nil {
		return err
	}
	return atomicfile.WriteNew(filepath.Join(dir, ownerFile), []byte(GUIDString(owner)+"\n"), 0o644)
}

// LoadKeys reads keys written by NewKeys from dir. A key may also be PKCS #8 or PKCS #1 PEM written
// by openssl.
func LoadKeys(dir string) (Keys, error) {
	return loadKeys(dir, true)
}

// LoadEnrolmentKeys reads what an enrolment needs from dir: the owner GUID, PK and KEK with their
// keys, which sign the updates, and the db certificate. It does not read the db key, which stays
// with whoever signs images.
func LoadEnrolmentKeys(dir string) (Keys, error) {
	return loadKeys(dir, false)
}

func loadKeys(dir string, dbKey bool) (Keys, error) {
	var k Keys
	for i, into := range []*KeyPair{&k.PK, &k.KEK, &k.DB} {
		var err error
		if *into, err = loadKeyPair(dir, keyFiles[i], i < 2 || dbKey); err != nil {
			return Keys{}, err
		}
	}
	path := filepath.Join(dir, ownerFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return Keys{}, err
	}
	if k.Owner, err = ParseGUID(strings.TrimSpace(string(data))); err != nil {
		return Keys{}, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// loadKeyPair reads the certificate called name in dir, and its key if withKey is true.
func loadKeyPair(dir, name string, withKey bool) (KeyPair, error) {
	return loadPair(filepath.Join(dir, name+".key"), filepath.Join(dir, name+".crt"), withKey)
}

// loadPair reads the certificate at certPath, and the key at keyPath if withKey is true.
func loadPair(keyPath, certPath string, withKey bool) (KeyPair, error) {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return KeyPair{}, err
	}
	cert, err := pki.ParseCertificate(data)
	if err != nil {
		return KeyPair{}, fmt.Errorf("%s: %w", certPath, err)
	}
	if !withKey {
		return KeyPair{Cert: cert}, nil
	}
	if data, err = os.ReadFile(keyPath); err != nil {
		return KeyPair{}, err
	}
	key, err := parseRSAKey(data)
	if err != nil {
		return KeyPair{}, fmt.Errorf("%s: %w", keyPath, err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return KeyPair{}, fmt.Errorf("%s is not the key of %s", keyPath, certPath)
	}
	return KeyPair{Cert: cert, Key: key}, nil
}

// parseRSAKey decodes an RSA private key in PEM, either PKCS #8 or PKCS #1.
func parseRSAKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM private key")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("the private key is not RSA, which firmware verifies Secure Boot signatures with")
		}
		return key, nil
	}
	return nil, fmt.Errorf("a PEM block of the type %q, not a private key", block.Type)
}

// NewGUID returns a random version 4 GUID in its stored form.
func NewGUID() ([16]byte, error) {
	var g [16]byte
	if _, err := rand.Read(g[:]); err != nil {
		return g, err
	}
	// The version is the top nibble of the third field, which is stored little-endian.
	g[7] = g[7]&0x0f | 0x40
	g[8] = g[8]&0x3f | 0x80
	return g, nil
}

// ParseGUID converts the text form of a GUID, such as 8be4df61-93ca-11d2-aa0d-00e098032b8c, to its
// stored form.
func ParseGUID(s string) ([16]byte, error) {
	parts := strings.Split(s, "-")
	if len(parts) != 5 || len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		return [16]byte{}, fmt.Errorf("%q is not a GUID", s)
	}
	b, err := hex.DecodeString(strings.Join(parts, ""))
	if err != nil {
		return [16]byte{}, fmt.Errorf("%q is not a GUID", s)
	}
	var d [8]byte
	copy(d[:], b[8:])
	return guid(binary.BigEndian.Uint32(b[0:]), binary.BigEndian.Uint16(b[4:]), binary.BigEndian.Uint16(b[6:]), d), nil
}
