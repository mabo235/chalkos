package secureboot

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	sharedKeys     Keys
	sharedKeysDir  string
	sharedKeysErr  error
	sharedKeysOnce sync.Once
)

// testKeys returns keys made by NewKeys and their directory. The tests share them, because
// generating RSA keys is slow.
func testKeys(t *testing.T) (Keys, string) {
	t.Helper()
	sharedKeysOnce.Do(func() {
		if sharedKeysDir, sharedKeysErr = os.MkdirTemp("", "secureboot-keys-"); sharedKeysErr != nil {
			return
		}
		if sharedKeysErr = NewKeys(sharedKeysDir, "test"); sharedKeysErr == nil {
			sharedKeys, sharedKeysErr = LoadKeys(sharedKeysDir)
		}
	})
	if sharedKeysErr != nil {
		t.Fatal(sharedKeysErr)
	}
	return sharedKeys, sharedKeysDir
}

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedKeysDir != "" {
		os.RemoveAll(sharedKeysDir)
	}
	os.Exit(code)
}

// TestSignUpdate signs a db update with the KEK. The update parses back with its time and data, and
// its signature lists contain the db certificate. The signature verifies only with the KEK's
// certificate and the same name, vendor and attributes.
func TestSignUpdate(t *testing.T) {
	k, _ := testKeys(t)
	data := X509SignatureLists(k.Owner, k.DB.Cert)
	u := Update{Name: "db", Vendor: ImageSecurityDatabase, Attributes: AttrAppend, Data: data}
	when := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	payload, err := SignUpdate(u, when, k.KEK.Cert, k.KEK.Key)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseUpdate(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Time.Equal(when) || !bytes.Equal(p.Data, data) {
		t.Fatalf("parsed %v, %x", p.Time, p.Data)
	}
	if err := p.Verify(u.Name, u.Vendor, u.Attributes, k.KEK.Cert); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what   string
		name   string
		vendor [16]byte
		attrs  uint32
	}{
		{"another name", "dbx", ImageSecurityDatabase, AttrAppend},
		{"another vendor", "db", GlobalVariable, AttrAppend},
		{"other attributes", "db", ImageSecurityDatabase, AttrReplace},
	} {
		if err := p.Verify(tc.name, tc.vendor, tc.attrs, k.KEK.Cert); err == nil {
			t.Errorf("verified for %s", tc.what)
		}
	}
	if err := p.Verify(u.Name, u.Vendor, u.Attributes, k.PK.Cert); err == nil {
		t.Error("verified with the wrong certificate")
	}
	certs, err := p.X509Certificates()
	if err != nil || len(certs) != 1 || !certs[0].Equal(k.DB.Cert) {
		t.Fatalf("certificates %v %v", certs, err)
	}

	// A tampered value no longer verifies.
	tampered := bytes.Clone(payload)
	tampered[len(tampered)-1] ^= 1
	if p, err := ParseUpdate(tampered); err != nil || p.Verify(u.Name, u.Vendor, u.Attributes, k.KEK.Cert) == nil {
		t.Errorf("a tampered update: %v", err)
	}
}

func TestParseUpdateRefuses(t *testing.T) {
	k, _ := testKeys(t)
	payload, err := SignUpdate(Update{Name: "PK", Vendor: GlobalVariable, Attributes: AttrReplace, Data: X509SignatureLists(k.Owner, k.PK.Cert)}, time.Now(), k.PK.Cert, k.PK.Key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what   string
		change func(b []byte) []byte
		want   string
	}{
		{"a short update", func(b []byte) []byte { return b[:30] }, "cut short"},
		{"a time with nanoseconds", func(b []byte) []byte { b[8] = 1; return b }, "EFI_TIME"},
		{"another revision", func(b []byte) []byte { b[21] = 1; return b }, "WIN_CERTIFICATE"},
		{"another certificate type", func(b []byte) []byte { b[24] ^= 1; return b }, "PKCS #7"},
		{"a length past the end", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[16:], uint32(len(b))); return b }, "length"},
	} {
		if _, err := ParseUpdate(tc.change(bytes.Clone(payload))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error about %s", tc.what, err, tc.want)
		}
	}
	// Data that is not a signature list parses, but X509Certificates refuses it.
	p, err := ParseUpdate(append(bytes.Clone(payload[:len(payload)-len(k.PK.Cert.Raw)-44]), "garbage"...))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.X509Certificates(); err == nil {
		t.Error("X509Certificates read garbage")
	}
	digest := make([]byte, 32)
	p.Data = signatureList(certSHA256, digest)
	if _, err := p.X509Certificates(); err == nil || !strings.Contains(err.Error(), "X.509") {
		t.Errorf("X509Certificates of a digest: %v", err)
	}
}

// TestSignUpdateAsSbvarsign checks that SignUpdate gives the same bytes as sbvarsign for a db
// update. sbvarsign writes the time of its run, so the test signs with that time. sbvarsign counts
// months from 0, so its time is copied unchanged.
func TestSignUpdateAsSbvarsign(t *testing.T) {
	if _, err := exec.LookPath("sbvarsign"); err != nil {
		t.Skip("sbvarsign not in PATH")
	}
	k, dir := testKeys(t)
	data := X509SignatureLists(k.Owner, k.DB.Cert)
	work := t.TempDir()
	esl := filepath.Join(work, "db.esl")
	if err := os.WriteFile(esl, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(work, "db.auth")
	cmd := exec.Command("sbvarsign", "--key", filepath.Join(dir, "KEK.key"), "--cert", filepath.Join(dir, "KEK.crt"),
		"--attr", "NON_VOLATILE,BOOTSERVICE_ACCESS,RUNTIME_ACCESS,TIME_BASED_AUTHENTICATED_WRITE_ACCESS,APPEND_WRITE", "--output", out, "db", esl)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sbvarsign: %v\n%s", err, b)
	}
	theirs, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseUpdate(theirs)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Verify("db", ImageSecurityDatabase, AttrAppend, k.KEK.Cert); err != nil {
		t.Errorf("sbvarsign's update does not verify: %v", err)
	}
	var efiTime [16]byte
	copy(efiTime[:], theirs)
	ours, err := signUpdate(Update{Name: "db", Vendor: ImageSecurityDatabase, Attributes: AttrAppend, Data: data}, efiTime, k.KEK.Cert, k.KEK.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ours, theirs) {
		t.Errorf("the update differs from sbvarsign's:\nours   %x\ntheirs %x", ours, theirs)
	}
}

// TestDBEntries reads X.509 certificates and SHA-256 image digests, which an update of db may
// contain, and refuses other entries.
func TestDBEntries(t *testing.T) {
	k, _ := testKeys(t)
	digest := make([]byte, 32)
	p := ParsedUpdate{Data: append(X509SignatureLists(k.Owner, k.DB.Cert), SHA256SignatureList(k.Owner, digest)...)}
	db, err := p.DBEntries()
	if err != nil || len(db.Certificates) != 1 || !db.Certificates[0].Equal(k.DB.Cert) || len(db.SHA256) != 1 || !bytes.Equal(db.SHA256[0], digest) {
		t.Errorf("DBEntries = %+v, %v", db, err)
	}
	p.Data = append(p.Data, signatureList(certSHA384, make([]byte, 48))...)
	if _, err := p.DBEntries(); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("DBEntries of a SHA-384 digest: %v", err)
	}
}
