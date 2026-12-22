package materials

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

const (
	testCert  = "-----BEGIN CERTIFICATE-----\nMAA=\n-----END CERTIFICATE-----\n"
	testKey   = "-----BEGIN PRIVATE KEY-----\nMAE=\n-----END PRIVATE KEY-----\n"
	testPub   = "-----BEGIN PUBLIC KEY-----\nMAI=\n-----END PUBLIC KEY-----\n"
	testCross = "-----BEGIN CERTIFICATE-----\nMAM=\n-----END CERTIFICATE-----\n"
)

// delivered returns a material of each type and a leaf, in the form in which they are delivered to
// a node.
func delivered() *nodev1.Materials {
	return &nodev1.Materials{Cluster: "lab", StoreVersion: 7, Materials: []*nodev1.Material{
		{Name: "ca", Type: "x509-ca", Current: []byte(testCert + testKey), Accepted: [][]byte{[]byte(testCert)}, CrossSigned: []byte(testCross)},
		{Name: "clusterToken", Type: "random", Current: []byte("token")},
		{Name: "encryptionKey", Type: "named-symmetric-key", Current: []byte("0123456789abcdef"), CurrentName: "k-1", Accepted: [][]byte{[]byte(`{"name":"k-0","key":"MDEyMw=="}`)}},
		{Name: "client", Type: "leaf", Leaf: []byte(testCert + testKey)},
		{Name: "tokenKey", Type: "signing-key", Current: []byte(testPub)},
	}}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out = append(out, rel+" "+info.Mode().Perm().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWriteAndRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "materials")
	if err := Write(dir, delivered()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		". -rwx------",
		"ca -rwx------", "ca/accepted.pem -r--------", "ca/cert.pem -r--------", "ca/cross.pem -r--------", "ca/key.pem -r--------",
		"client -rwx------", "client/cert.pem -r--------", "client/key.pem -r--------",
		"clusterToken -rwx------", "clusterToken/value -r--------",
		"encryptionKey -rwx------", "encryptionKey/accepted.json -r--------", "encryptionKey/key -r--------", "encryptionKey/name -r--------",
		"materials.json -r--------",
		"tokenKey -rwx------", "tokenKey/pub.pem -r--------",
	}
	if got := files(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
	index, err := ReadIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	if index.Cluster != "lab" || index.StoreVersion != 7 || index.Materials["ca"].Type != X509CA || index.Materials["ca"].Digest != Digest(delivered().Materials[0]) {
		t.Fatalf("index = %+v", index)
	}
	ca, err := Read(dir, "ca")
	if err != nil {
		t.Fatal(err)
	}
	if string(ca.Cert) != testCert || string(ca.Key) != testKey || string(ca.Accepted) != testCert || string(ca.Cross) != testCross {
		t.Fatalf("ca = cert %q key %q accepted %q cross %q", ca.Cert, ca.Key, ca.Accepted, ca.Cross)
	}
	enc, err := Read(dir, "encryptionKey")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := enc.AcceptedKeys()
	if err != nil || enc.Name != "k-1" || string(enc.KeyBytes) != "0123456789abcdef" || len(keys) != 1 || keys[0].Name != "k-0" || string(keys[0].Key) != "0123" {
		t.Fatalf("encryptionKey = %q %q %+v, %v", enc.Name, enc.KeyBytes, keys, err)
	}

	// A second delivery replaces the whole set.
	fewer := &nodev1.Materials{Cluster: "lab", StoreVersion: 8, Materials: delivered().Materials[1:2]}
	if err := Write(dir, fewer); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir, "ca"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Read(ca) after the second write = %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ca")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ca's directory is left: %v", err)
	}
	if stale, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), ".materials-*")); len(stale) > 0 {
		t.Fatalf("left %q", stale)
	}
}

func TestReadIndexWithoutMaterials(t *testing.T) {
	if _, err := ReadIndex(filepath.Join(t.TempDir(), "materials")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadIndex = %v, want ErrNotExist", err)
	}
}

func TestWriteRefusesWhatTheTypeDoesNotHold(t *testing.T) {
	for _, m := range []*nodev1.Material{
		{Name: "ca", Type: "x509-ca", Current: []byte(testCert), Leaf: []byte(testCert)},
		{Name: "ca", Type: "x509-ca", Current: []byte(testCert + testKey + testKey)},
		{Name: "token", Type: "random"},
		{Name: "token", Type: "random", Current: []byte("v"), CrossSigned: []byte(testCross)},
		{Name: "client", Type: "leaf", Leaf: []byte(testCert + testKey), CrossSigned: []byte(testCross)},
		{Name: "enc", Type: "named-symmetric-key", Current: []byte("k")},
		{Name: "x", Type: "password", Current: []byte("v")},
		{Name: "../x", Type: "random", Current: []byte("v")},
	} {
		if err := Write(filepath.Join(t.TempDir(), "materials"), &nodev1.Materials{Materials: []*nodev1.Material{m}}); err == nil {
			t.Errorf("Write(%v) passed", m)
		}
	}
}

// noNode returns the node argument for a test that grants Node to no unit. The test fails if it is
// called.
func noNode(t *testing.T) func() (Files, error) {
	return func() (Files, error) {
		t.Error("the node's certificate was read for a grant without node")
		return Files{}, nil
	}
}

// A unit that is granted Node gets the node's certificate and key. Grant only reads them for such a
// unit.
func TestGrantNode(t *testing.T) {
	dir, run := filepath.Join(t.TempDir(), "materials"), t.TempDir()
	if err := Write(dir, delivered()); err != nil {
		t.Fatal(err)
	}
	node := func() (Files, error) { return NodeFiles([]byte(testCert + testKey)) }
	changed, err := Grant(run, map[string][]string{"agent.service": {Node, "ca"}}, dir, node)
	if err != nil || !slices.Equal(changed, []string{"agent.service"}) {
		t.Fatalf("Grant = %v, %v", changed, err)
	}
	for file, want := range map[string]string{"node.cert.pem": testCert, "node.key.pem": testKey} {
		if data, _ := os.ReadFile(filepath.Join(run, "materials", "agent.service", file)); string(data) != want {
			t.Errorf("%s = %q", file, data)
		}
	}
	if _, err := NodeFiles([]byte(testCert)); err == nil {
		t.Error("a node certificate without its key was taken")
	}
}

func TestGrant(t *testing.T) {
	dir, run := filepath.Join(t.TempDir(), "materials"), t.TempDir()
	if err := Write(dir, delivered()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(run, "materials", "old.service"), 0o700); err != nil {
		t.Fatal(err)
	}
	grants := map[string][]string{"acmedb.service": {"ca", "clusterToken"}, "other.service": {"missing"}}
	if _, err := Grant(run, grants, dir, noNode(t)); err != nil {
		t.Fatal(err)
	}
	want := []string{
		". -rwx------",
		"acmedb.service -rwx------",
		"acmedb.service/ca.accepted.pem -rw-------", "acmedb.service/ca.cert.pem -rw-------", "acmedb.service/ca.cross.pem -rw-------", "acmedb.service/ca.key.pem -rw-------",
		"acmedb.service/clusterToken.value -rw-------",
		"other.service -rwx------",
	}
	if got := files(t, filepath.Join(run, "materials")); !slices.Equal(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
	if data, _ := os.ReadFile(filepath.Join(run, "materials", "acmedb.service", "clusterToken.value")); !bytes.Equal(data, []byte("token")) {
		t.Fatalf("clusterToken.value = %q", data)
	}
}

func TestDigestIgnoresNothingButOrder(t *testing.T) {
	a, b := delivered().Materials[0], delivered().Materials[0]
	if Digest(a) != Digest(b) {
		t.Fatal("equal materials have different digests")
	}
	b.Current = []byte(testCert)
	if Digest(a) == Digest(b) {
		t.Fatal("a changed current keeps the digest")
	}
}

// A snapshot has one complete generation of the materials. Here a Write exchanges the directory
// after the snapshot has read one of the leaf's two files. The snapshot must then have the new
// generation, and never the old certificate with the new key.
func TestOpenReadsOneGeneration(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "materials")
	if err := Write(dir, delivered()); err != nil {
		t.Fatal(err)
	}
	const newCert = "-----BEGIN CERTIFICATE-----\nMAM=\n-----END CERTIFICATE-----\n"
	const newKey = "-----BEGIN PRIVATE KEY-----\nMAQ=\n-----END PRIVATE KEY-----\n"
	next := &nodev1.Materials{Cluster: "lab", StoreVersion: 8, Materials: []*nodev1.Material{
		{Name: "ca", Type: "x509-ca", Current: []byte(newCert + newKey)},
		{Name: "client", Type: "leaf", Leaf: []byte(newCert + newKey)},
	}}
	written, leafReads := false, 0
	readHook = func(file string) {
		if file != filepath.Join("client", "cert.pem") && file != filepath.Join("client", "key.pem") {
			return
		}
		// This is the second file of the leaf. The first was read from the old generation, whatever
		// the order of the directory.
		if leafReads++; !written && leafReads == 2 {
			written = true
			if err := Write(dir, next); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { readHook = nil })
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !written {
		t.Fatal("the snapshot read no second client file")
	}
	if s.Index.StoreVersion != 8 {
		t.Errorf("the snapshot holds store version %d, want the new generation's 8", s.Index.StoreVersion)
	}
	for _, name := range []string{"ca", "client"} {
		f, err := s.Read(name)
		if err != nil {
			t.Fatal(err)
		}
		if string(f.Cert) != newCert || string(f.Key) != newKey {
			t.Errorf("%s = cert %q key %q, want the new generation's", name, f.Cert, f.Key)
		}
	}
	if _, err := s.Read("clusterToken"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Read(clusterToken) = %v, want ErrNotExist", err)
	}
	if _, err := Open(filepath.Join(t.TempDir(), "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of no materials = %v, want ErrNotExist", err)
	}
}

// Grant returns the granted units whose copies changed. It returns none if nothing changed, and no
// unit that is no longer granted.
func TestGrantReportsChangedUnits(t *testing.T) {
	dir, run := filepath.Join(t.TempDir(), "materials"), t.TempDir()
	ms := delivered()
	if err := Write(dir, ms); err != nil {
		t.Fatal(err)
	}
	grants := map[string][]string{"a.service": {"clusterToken"}, "b.service": {"ca"}}
	if changed, err := Grant(run, grants, dir, noNode(t)); err != nil || !slices.Equal(changed, []string{"a.service", "b.service"}) {
		t.Fatalf("the first Grant = %v, %v", changed, err)
	}
	if changed, err := Grant(run, grants, dir, noNode(t)); err != nil || len(changed) != 0 {
		t.Errorf("a Grant of what the units hold = %v, %v", changed, err)
	}
	for _, m := range ms.Materials {
		if m.Name == "clusterToken" {
			m.Current = []byte("new token")
		}
	}
	if err := Write(dir, ms); err != nil {
		t.Fatal(err)
	}
	if changed, err := Grant(run, grants, dir, noNode(t)); err != nil || !slices.Equal(changed, []string{"a.service"}) {
		t.Errorf("a Grant after clusterToken changed = %v, %v; want a.service", changed, err)
	}
	if changed, err := Grant(run, map[string][]string{"b.service": {"ca"}}, dir, noNode(t)); err != nil || len(changed) != 0 {
		t.Errorf("a Grant that drops a.service = %v, %v; want none", changed, err)
	}
}

// Stale returns the units whose files differ from the node's current materials, for example because
// Grant was interrupted after new materials were written. Grant records the time when it changes a
// unit's files, and does not update it for a unit whose files stay the same.
func TestStaleAndChanged(t *testing.T) {
	dir, run := filepath.Join(t.TempDir(), "materials"), t.TempDir()
	ms := delivered()
	if err := Write(dir, ms); err != nil {
		t.Fatal(err)
	}
	grants := map[string][]string{"a.service": {"clusterToken"}, "b.service": {"ca"}}
	if stale, err := Stale(run, grants, dir, noNode(t)); err != nil || !slices.Equal(stale, []string{"a.service", "b.service"}) {
		t.Fatalf("Stale before any Grant = %v, %v", stale, err)
	}
	if _, err := Grant(run, grants, dir, noNode(t)); err != nil {
		t.Fatal(err)
	}
	first, err := Changed(run, "b.service")
	if err != nil || first == 0 {
		t.Fatalf("Changed after the Grant = %v, %v", first, err)
	}
	for _, m := range ms.Materials {
		if m.Name == "clusterToken" {
			m.Current = []byte("new token")
		}
	}
	if err := Write(dir, ms); err != nil {
		t.Fatal(err)
	}
	if stale, err := Stale(run, grants, dir, noNode(t)); err != nil || !slices.Equal(stale, []string{"a.service"}) {
		t.Errorf("Stale after clusterToken changed = %v, %v; want a.service", stale, err)
	}
	if err := MarkChanged(run, "a.service", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Grant(run, grants, dir, noNode(t)); err != nil {
		t.Fatal(err)
	}
	if stale, err := Stale(run, grants, dir, noNode(t)); err != nil || len(stale) != 0 {
		t.Errorf("Stale after the Grant = %v, %v; want none", stale, err)
	}
	if a, err := Changed(run, "a.service"); err != nil || a < first {
		t.Errorf("Changed(a) = %v, %v; want the second Grant's time, after %v", a, err, first)
	}
	if b, err := Changed(run, "b.service"); err != nil || b != first.Truncate(time.Microsecond) {
		t.Errorf("Changed(b) = %v, %v; want the first Grant's %v", b, err, first)
	}
}

// If Grant is interrupted after it copied a unit's files but before it recorded when the copy
// finished, the unit is stale although its files match, because it may have started during the
// copy. The next Grant returns the unit as changed, so that the caller restarts it, and records
// that the copy finished.
func TestGrantFinishesAnInterruptedCopy(t *testing.T) {
	dir, run := filepath.Join(t.TempDir(), "materials"), t.TempDir()
	if err := Write(dir, delivered()); err != nil {
		t.Fatal(err)
	}
	grants := map[string][]string{"a.service": {"clusterToken"}, "b.service": {"ca"}}
	if _, err := Grant(run, grants, dir, noNode(t)); err != nil {
		t.Fatal(err)
	}
	// This is the state after an interruption: the copy is marked as unfinished and the recorded
	// time is an old one.
	if err := os.MkdirAll(filepath.Dir(copyingFile(run, "a.service")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyingFile(run, "a.service"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MarkChanged(run, "a.service", 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if stale, err := Stale(run, grants, dir, noNode(t)); err != nil || !slices.Equal(stale, []string{"a.service"}) {
			t.Fatalf("Stale after the interrupted copy = %v, %v; want a.service", stale, err)
		}
	}
	changed, err := Grant(run, grants, dir, noNode(t))
	if err != nil || !slices.Equal(changed, []string{"a.service"}) {
		t.Fatalf("Grant after the interrupted copy = %v, %v; want a.service changed", changed, err)
	}
	if stale, err := Stale(run, grants, dir, noNode(t)); err != nil || len(stale) != 0 {
		t.Errorf("Stale after the Grant = %v, %v; want none", stale, err)
	}
	if at, err := Changed(run, "a.service"); err != nil || at == 0 {
		t.Errorf("Changed(a) = %v, %v; want the Grant's time", at, err)
	}
	if changed, err := Grant(run, grants, dir, noNode(t)); err != nil || len(changed) != 0 {
		t.Errorf("Grant once the copy finished = %v, %v; want nothing changed", changed, err)
	}
}

// selfSigned returns a PEM certificate that is valid from notBefore to notAfter, and its PEM key.
func selfSigned(t *testing.T, notBefore, notAfter time.Time) (cert, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "lab"}, NotBefore: notBefore, NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))
}

// The index has each material's type, whether the node has its key, the validity of a certificate,
// the name of a named key, and the number of other accepted values. It never has the material's
// secret bytes.
func TestIndexDescribesWithoutSecrets(t *testing.T) {
	notBefore, notAfter := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2036, 12, 1, 0, 0, 0, 0, time.UTC)
	cert, key := selfSigned(t, notBefore, notAfter)
	ms := delivered()
	ms.Materials[0].Current = []byte(cert + key)
	ms.Materials = append(ms.Materials, &nodev1.Material{Name: "trustOnly", Type: "x509-ca", Current: []byte(cert)})
	dir := filepath.Join(t.TempDir(), "materials")
	if err := Write(dir, ms); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{`"token"`, "0123456789abcdef", "MAE=", "PRIVATE KEY"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("the index holds %q:\n%s", secret, data)
		}
	}
	index, err := ReadIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	want := map[string]IndexEntry{
		"ca":            {Type: X509CA, Key: &yes, NotBefore: &notBefore, NotAfter: &notAfter, Accepted: 1, CrossSigned: true},
		"trustOnly":     {Type: X509CA, Key: &no, NotBefore: &notBefore, NotAfter: &notAfter},
		"clusterToken":  {Type: Random},
		"encryptionKey": {Type: NamedSymmetricKey, KeyName: "k-1", Accepted: 1},
		// The certificate of the test's leaf is not valid X.509, so it has no validity.
		"client":   {Type: Leaf, Key: &yes},
		"tokenKey": {Type: SigningKey, Key: &no},
	}
	for name, w := range want {
		got := index.Materials[name]
		w.Digest = got.Digest
		if !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %s, want %s", name, describe(got), describe(w))
		}
		if got.Digest == "" {
			t.Errorf("%s has no digest", name)
		}
	}
}

func describe(e IndexEntry) string {
	data, _ := json.Marshal(e)
	return string(data)
}
