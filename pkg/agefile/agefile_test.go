package agefile

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/plugin"
	"golang.org/x/crypto/ssh"
)

func TestParseRecipientRejectsUnknown(t *testing.T) {
	if _, err := ParseRecipient("github:someone", nil); err == nil {
		t.Error("accepted an unknown recipient type")
	}
}

func TestParseIdentitiesDoesNotEchoLines(t *testing.T) {
	_, err := ParseIdentities([]byte("my-secret-password\n"), nil, nil, nil)
	if err == nil || strings.Contains(err.Error(), "my-secret-password") {
		t.Errorf("err = %v, want an error that does not repeat the line", err)
	}
}

func TestParseRecipientRejectsSecretKey(t *testing.T) {
	input := "AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ"
	_, err := ParseRecipient(input, nil)
	if err == nil {
		t.Fatal("accepted a secret key as a recipient")
	}
	if strings.Contains(err.Error(), input) {
		t.Errorf("err = %v, want an error that does not repeat the input", err)
	}
	// Upper and lower case must both be refused, though age itself prints the prefix in upper case.
	if _, err := ParseRecipient(strings.ToLower(input), nil); err == nil {
		t.Error("accepted a lower-case secret key as a recipient")
	}
}

func TestParseRecipientPluginRequiresUI(t *testing.T) {
	recipient := plugin.EncodeRecipient("yubikey", []byte{1, 2, 3, 4})
	if _, err := ParseRecipient(recipient, nil); err == nil {
		t.Error("accepted a plugin recipient without a UI")
	}
}

func TestParseIdentitiesPluginRequiresUI(t *testing.T) {
	identity := plugin.EncodeIdentity("yubikey", []byte{1, 2, 3, 4})
	if _, err := ParseIdentities([]byte(identity+"\n"), nil, nil, nil); err == nil {
		t.Error("accepted a plugin identity without a UI")
	}
}

func TestParseIdentitiesSSHNilPassphrase(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	protected, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseIdentities(pem.EncodeToMemory(protected), nil, nil, nil); err == nil {
		t.Error("accepted an encrypted SSH key without a passphrase callback")
	}
}

func TestParseIdentitiesSSHNilPublicKeyCallback(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy PEM encryption is the one SSH key format without an embedded public key.
	//lint:ignore SA1019 the test needs a key that carries no public key
	block, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key), []byte("hunter2"), x509.PEMCipherAES128)
	if err != nil {
		t.Fatal(err)
	}
	passphrase := func() ([]byte, error) { return []byte("hunter2"), nil }
	if _, err := ParseIdentities(pem.EncodeToMemory(block), nil, passphrase, nil); err == nil {
		t.Error("accepted an SSH key with no embedded public key and no public key callback")
	}
}

func TestParseRecipientRefusesLegacy(t *testing.T) {
	//lint:ignore SA1019 the test needs a legacy X25519 recipient
	x25519, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, recipient, kind string }{
		{"X25519", x25519.Recipient().String(), "X25519"},
		{"SSH", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), "SSH"},
		{"P-256 tag", plugin.EncodeRecipient("tag", compressP256(p256.PublicKey().Bytes())), "P-256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRecipient(tc.recipient, ui())
			if err == nil {
				t.Fatal("accepted a recipient that is not post-quantum")
			}
			for _, want := range []string{tc.kind, "not post-quantum", MigrationDoc} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to name %q", err, want)
				}
			}
		})
	}
}

func TestParseRecipientPostQuantum(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseRecipient(id.Recipient().String(), ui())
	if err != nil {
		t.Fatal(err)
	}
	data, err := Encrypt([]byte("secret"), r)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Decrypt(data, func() ([]age.Identity, error) { return []age.Identity{id}, nil })
	if err != nil || string(plain) != "secret" {
		t.Fatalf("Decrypt = %q, %v, want secret", plain, err)
	}

	// The identity of a hybrid tag recipient lives in a hardware key's plugin, so the test can only
	// encrypt.
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	p256, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tagpq := plugin.EncodeRecipient("tagpq", append(dk.EncapsulationKey().Bytes(), p256.PublicKey().Bytes()...))
	r, err = ParseRecipient(tagpq, ui())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Encrypt([]byte("secret"), r); err != nil {
		t.Fatal(err)
	}
}

func TestParseRecipientAcceptsPlugin(t *testing.T) {
	if _, err := ParseRecipient(plugin.EncodeRecipient("yubikey", []byte{1, 2, 3, 4}), ui()); err != nil {
		t.Error(err)
	}
}

func ui() *plugin.ClientUI {
	return plugin.NewTerminalUI(func(string, ...any) {}, func(string, ...any) {})
}

// compressP256 compresses an uncompressed P-256 point into the form used in tag recipients.
func compressP256(point []byte) []byte {
	x, y := point[1:33], point[33:]
	return append([]byte{2 | y[31]&1}, x...)
}
