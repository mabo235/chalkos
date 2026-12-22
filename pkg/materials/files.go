package materials

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// IndexFile is a file in a node's materials directory. It has the cluster of the materials, the
// version of the store they come from, and a description of each material without its secret bytes.
// Rules read it as the built-in fact materials.
const IndexFile = "materials.json"

// Index describes the content of a node's materials directory. It has the cluster and store version
// of the delivery that wrote it, and each material's public description by name.
type Index struct {
	Cluster      string                `json:"cluster"`
	StoreVersion uint64                `json:"storeVersion"`
	Materials    map[string]IndexEntry `json:"materials"`
}

// IndexEntry describes a material in an Index. It only has what a node may disclose about the
// material and never its secret bytes.
type IndexEntry struct {
	Type   Type   `json:"type"`
	Digest string `json:"digest"`
	// Key says whether the node has the private key of an x509-ca, a signing-key or a leaf. It is
	// nil for the other types, whose value is the secret itself.
	Key *bool `json:"key,omitempty"`
	// NotBefore and NotAfter are the validity of a leaf or of an x509-ca's current certificate.
	NotBefore *time.Time `json:"notBefore,omitempty"`
	NotAfter  *time.Time `json:"notAfter,omitempty"`
	// KeyName is the current name of a named-symmetric-key, such as the key's name in an encryption
	// config.
	KeyName string `json:"keyName,omitempty"`
	// Accepted is the number of values that the node accepts besides the current one. It is more
	// than zero while the material rotates.
	Accepted int `json:"accepted"`
	// CrossSigned says whether the node has the cross certificate of an x509-ca. It only exists
	// during a rotation that records one.
	CrossSigned bool `json:"crossSigned,omitempty"`
}

// Describe returns the description of the delivered material m without its secret bytes. It refuses
// the same materials as FilesOf. A certificate that is not valid X.509 has no validity in the
// description.
func Describe(m *nodev1.Material) (IndexEntry, error) {
	f, err := FilesOf(m)
	if err != nil {
		return IndexEntry{}, err
	}
	e := IndexEntry{Type: f.Type, Digest: Digest(m), Accepted: len(m.GetAccepted()), CrossSigned: len(f.Cross) > 0}
	switch f.Type {
	case X509CA, Leaf:
		key := len(f.Key) > 0
		e.Key = &key
		if block, _ := pem.Decode(f.Cert); block != nil {
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
				notBefore, notAfter := cert.NotBefore.UTC(), cert.NotAfter.UTC()
				e.NotBefore, e.NotAfter = &notBefore, &notAfter
			}
		}
	case SigningKey:
		key := len(f.Key) > 0
		e.Key = &key
	case NamedSymmetricKey:
		e.KeyName = f.Name
	}
	return e, nil
}

// NamedKey is an accepted value of a named-symmetric-key, with its name and the bytes of its key.
type NamedKey struct {
	Name string `json:"name"`
	Key  []byte `json:"key"`
}

// Files is a material in the form in which a node stores it. The fields that are set depend on the
// type:
//
//   - x509-ca: Cert, Key if it is shared with its key, Accepted with PEM certificates, and Cross with
//     its cross certificate during a rotation;
//   - signing-key: Key, or Public if it is shared as trust, and Accepted with PEM public keys;
//   - named-symmetric-key: Name, KeyBytes, and Accepted with the JSON of its NamedKeys;
//   - random: Value, and Accepted with the JSON of its old values;
//   - leaf: Cert and Key.
type Files struct {
	Type                        Type
	Cert, Key, Public, Accepted []byte
	Cross                       []byte
	Value, KeyBytes             []byte
	Name                        string
}

// String returns the material's type. It never prints a key or a value.
func (f Files) String() string { return fmt.Sprintf("materials.Files{type: %s, redacted}", f.Type) }

// GoString redacts like String.
func (f Files) GoString() string { return f.String() }

// files returns the material's files by name, without the empty ones.
func (f Files) files() map[string][]byte {
	out := map[string][]byte{}
	add := func(name string, data []byte) {
		if len(data) > 0 {
			out[name] = data
		}
	}
	add("cert.pem", f.Cert)
	add("key.pem", f.Key)
	add("pub.pem", f.Public)
	add("cross.pem", f.Cross)
	add("value", f.Value)
	add("key", f.KeyBytes)
	add("name", []byte(f.Name))
	switch f.Type {
	case NamedSymmetricKey, Random:
		add("accepted.json", f.Accepted)
	default:
		add("accepted.pem", f.Accepted)
	}
	return out
}

// FilesOf converts a delivered material into the files that a node stores for it. It refuses a
// material with content that its type does not have.
func FilesOf(m *nodev1.Material) (Files, error) {
	f := Files{Type: Type(m.GetType())}
	fail := func(format string, args ...any) (Files, error) {
		return Files{}, fmt.Errorf("material %s: "+format, append([]any{m.GetName()}, args...)...)
	}
	if f.Type != Leaf && len(m.GetLeaf()) > 0 {
		return fail("only a leaf holds a leaf")
	}
	if f.Type != NamedSymmetricKey && m.GetCurrentName() != "" {
		return fail("only a named-symmetric-key has a name")
	}
	if f.Type != X509CA && len(m.GetCrossSigned()) > 0 {
		return fail("only an x509-ca holds a cross certificate")
	}
	switch f.Type {
	case X509CA, Leaf:
		data := m.GetCurrent()
		if f.Type == Leaf {
			data = m.GetLeaf()
			if len(m.GetCurrent())+len(m.GetAccepted()) > 0 {
				return fail("a leaf holds its certificate and key alone")
			}
		}
		var err error
		if f.Cert, f.Key, err = splitPEM(data); err != nil {
			return fail("%w", err)
		}
		if len(f.Cert) == 0 || (f.Type == Leaf && len(f.Key) == 0) {
			return fail("holds no certificate and key")
		}
		f.Accepted = bytes.Join(m.GetAccepted(), nil)
		if f.Type == X509CA {
			f.Cross = m.GetCrossSigned()
		}
	case SigningKey:
		block, _ := pem.Decode(m.GetCurrent())
		switch {
		case block == nil:
			return fail("holds no PEM key")
		case block.Type == "PUBLIC KEY":
			f.Public = m.GetCurrent()
		default:
			f.Key = m.GetCurrent()
		}
		f.Accepted = bytes.Join(m.GetAccepted(), nil)
	case NamedSymmetricKey:
		if m.GetCurrentName() == "" || len(m.GetCurrent()) == 0 {
			return fail("a named-symmetric-key holds a name and a key")
		}
		f.Name, f.KeyBytes = m.GetCurrentName(), m.GetCurrent()
		if len(m.GetAccepted()) > 0 {
			keys := make([]NamedKey, 0, len(m.GetAccepted()))
			for _, a := range m.GetAccepted() {
				var k NamedKey
				if err := json.Unmarshal(a, &k); err != nil || k.Name == "" || len(k.Key) == 0 {
					return fail("an accepted key is no JSON {\"name\", \"key\"}")
				}
				keys = append(keys, k)
			}
			f.Accepted, _ = json.Marshal(keys)
		}
	case Random:
		if len(m.GetCurrent()) == 0 {
			return fail("holds no value")
		}
		f.Value = m.GetCurrent()
		if len(m.GetAccepted()) > 0 {
			f.Accepted, _ = json.Marshal(m.GetAccepted())
		}
	default:
		return fail("type %q is none of x509-ca, signing-key, named-symmetric-key, random, leaf", m.GetType())
	}
	return f, nil
}

// splitPEM splits PEM data into its certificates and its key.
func splitPEM(data []byte) (certs, key []byte, err error) {
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			if len(bytes.TrimSpace(rest)) > 0 {
				return nil, nil, errors.New("holds data that is no PEM")
			}
			return certs, key, nil
		}
		if block.Type == "CERTIFICATE" {
			certs = append(certs, pem.EncodeToMemory(block)...)
			continue
		}
		if key != nil {
			return nil, nil, errors.New("holds two keys")
		}
		key = pem.EncodeToMemory(block)
	}
}

// AcceptedKeys returns the accepted keys of a named-symmetric-key.
func (f Files) AcceptedKeys() ([]NamedKey, error) {
	if len(f.Accepted) == 0 {
		return nil, nil
	}
	var keys []NamedKey
	err := json.Unmarshal(f.Accepted, &keys)
	return keys, err
}

// Digest identifies a delivered material by the SHA-256 of its deterministic protobuf encoding.
func Digest(m *nodev1.Material) string {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Status returns what the node's Status reports about the materials in the index, in name order.
// The pending units are missing, because only chalkd knows them.
func (i Index) Status() *nodev1.MaterialsStatus {
	st := &nodev1.MaterialsStatus{Cluster: i.Cluster, StoreVersion: i.StoreVersion}
	for _, name := range slices.Sorted(maps.Keys(i.Materials)) {
		e := i.Materials[name]
		d := &nodev1.MaterialDigest{Name: name, Digest: e.Digest, Type: string(e.Type), Key: e.Key, KeyName: e.KeyName, Accepted: uint32(e.Accepted)}
		if e.NotBefore != nil {
			d.NotBefore = timestamppb.New(*e.NotBefore)
		}
		if e.NotAfter != nil {
			d.NotAfter = timestamppb.New(*e.NotAfter)
		}
		st.Materials = append(st.Materials, d)
	}
	return st
}

// IndexOf returns the index that Write writes for ms.
func IndexOf(ms *nodev1.Materials) (Index, error) {
	index := Index{Cluster: ms.GetCluster(), StoreVersion: ms.GetStoreVersion(), Materials: map[string]IndexEntry{}}
	for _, m := range ms.GetMaterials() {
		e, err := Describe(m)
		if err != nil {
			return Index{}, err
		}
		index.Materials[m.GetName()] = e
	}
	return index, nil
}

// Write replaces the materials below dir with ms. It writes IndexFile and a directory with the
// files of each material, which only root can read. The new set is written next to dir and then
// exchanged with it in one rename. A reader therefore always finds a complete set, even after a
// power cut.
func Write(dir string, ms *nodev1.Materials) error {
	index := Index{Cluster: ms.GetCluster(), StoreVersion: ms.GetStoreVersion(), Materials: map[string]IndexEntry{}}
	sets := map[string]map[string][]byte{}
	for _, m := range ms.GetMaterials() {
		if !namePattern.MatchString(m.GetName()) {
			return fmt.Errorf("material %q: a name starts with a lower-case letter and holds letters and digits", m.GetName())
		}
		if _, ok := sets[m.GetName()]; ok {
			return fmt.Errorf("material %s: delivered twice", m.GetName())
		}
		f, err := FilesOf(m)
		if err != nil {
			return err
		}
		e, err := Describe(m)
		if err != nil {
			return err
		}
		sets[m.GetName()] = f.files()
		index.Materials[m.GetName()] = e
	}
	parent := filepath.Dir(dir)
	if err := atomicfile.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if err := removeStale(dir); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o700); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		if err := os.Mkdir(filepath.Join(tmp, name), 0o700); err != nil {
			return err
		}
		for file, data := range sets[name] {
			if err := atomicfile.WriteNew(filepath.Join(tmp, name, file), data, 0o400); err != nil {
				return err
			}
		}
		if err := atomicfile.SyncDir(filepath.Join(tmp, name)); err != nil {
			return err
		}
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteNew(filepath.Join(tmp, IndexFile), append(data, '\n'), 0o400); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(tmp); err != nil {
		return err
	}
	// The old set is now at tmp, and the deferred RemoveAll removes it.
	err = unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dir, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.ENOENT) {
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		return fmt.Errorf("replace %s: %w", dir, err)
	}
	return atomicfile.SyncDir(parent)
}

// removeStale removes sets that an interrupted Write left next to dir.
func removeStale(dir string) error {
	stale, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+"-*"))
	if err != nil {
		return err
	}
	for _, p := range stale {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

// ReadIndex reads the index of the materials below dir. The error wraps fs.ErrNotExist if the node
// has no materials.
func ReadIndex(dir string) (Index, error) {
	data, err := os.ReadFile(filepath.Join(dir, IndexFile))
	if err != nil {
		return Index{}, err
	}
	var index Index
	if err := json.Unmarshal(data, &index); err != nil {
		return Index{}, fmt.Errorf("parse %s: %w", filepath.Join(dir, IndexFile), err)
	}
	return index, nil
}

// Snapshot is a complete generation of the materials below a directory.
type Snapshot struct {
	Index Index
	files map[string]Files
}

// readHook, when set, is called before each file of a material is read, with the file's path
// relative to the materials directory. A test uses it to write a new generation during a read.
var readHook func(file string)

// Open reads one complete generation of the materials below dir. If a Write exchanges the directory
// during the read, Open reads the new one. The error wraps fs.ErrNotExist if the node has no
// materials.
func Open(dir string) (Snapshot, error) {
	for range 10 {
		s, replaced, err := open(dir)
		if !replaced {
			return s, err
		}
	}
	return Snapshot{}, fmt.Errorf("the materials below %s changed each time they were read", dir)
}

// open reads the materials below dir through one handle of the directory. replaced is true if a
// Write exchanged the directory in the meantime. That Write then removes the files that open was
// reading.
func open(dir string) (_ Snapshot, replaced bool, _ error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Snapshot{}, false, err
	}
	defer root.Close()
	s, err := read(root, dir)
	// If dir is still the same directory, no Write has exchanged it. An old generation cannot come
	// back, because the open handle prevents its inode from being reused.
	held, statErr := root.Stat(".")
	now, nowErr := os.Stat(dir)
	if statErr != nil || nowErr != nil || !os.SameFile(held, now) {
		return Snapshot{}, true, nil
	}
	return s, false, err
}

// read reads the index and all its materials below root, whose path is dir.
func read(root *os.Root, dir string) (Snapshot, error) {
	data, err := root.ReadFile(IndexFile)
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{files: map[string]Files{}}
	if err := json.Unmarshal(data, &s.Index); err != nil {
		return Snapshot{}, fmt.Errorf("parse %s: %w", filepath.Join(dir, IndexFile), err)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Index.Materials)) {
		f, err := readMaterial(root, name, s.Index.Materials[name].Type)
		if err != nil {
			// Do not wrap the error. With fs.ErrNotExist, a caller would think that the node does
			// not have the material, although it is in the index.
			return Snapshot{}, fmt.Errorf("material %s: %s", name, err)
		}
		s.files[name] = f
	}
	return s, nil
}

// readMaterial reads the files of the material name, which has the type typ, below root.
func readMaterial(root *os.Root, name string, typ Type) (Files, error) {
	f := Files{Type: typ}
	fields := map[string]*[]byte{
		"cert.pem": &f.Cert, "key.pem": &f.Key, "pub.pem": &f.Public, "value": &f.Value, "key": &f.KeyBytes,
		"accepted.pem": &f.Accepted, "accepted.json": &f.Accepted, "cross.pem": &f.Cross,
	}
	d, err := root.Open(name)
	if err != nil {
		return Files{}, err
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return Files{}, err
	}
	for _, e := range entries {
		file := filepath.Join(name, e.Name())
		if readHook != nil {
			readHook(file)
		}
		data, err := root.ReadFile(file)
		if err != nil {
			return Files{}, err
		}
		if e.Name() == "name" {
			f.Name = string(data)
		} else if field, ok := fields[e.Name()]; ok {
			*field = data
		}
	}
	return f, nil
}

// Read returns the material name from the snapshot. The error wraps fs.ErrNotExist if the snapshot
// does not have it.
func (s Snapshot) Read(name string) (Files, error) {
	f, ok := s.files[name]
	if !ok {
		return Files{}, fmt.Errorf("material %s: %w", name, fs.ErrNotExist)
	}
	return f, nil
}

// Read reads one material below dir from a snapshot. The error wraps fs.ErrNotExist if the node
// does not have the material.
func Read(dir, name string) (Files, error) {
	s, err := Open(dir)
	if err != nil {
		return Files{}, err
	}
	return s.Read(name)
}

// GrantDir returns the directory below runDir in which Grant puts the unit's files.
func GrantDir(runDir, unit string) string { return filepath.Join(runDir, "materials", unit) }

// changedFile returns the file below runDir with the time when Grant last changed the unit's files.
func changedFile(runDir, unit string) string {
	return filepath.Join(runDir, "materials-changed", unit)
}

// copyingFile returns the file below runDir that marks an unfinished copy of the unit's files by
// Grant. A unit may start during the copy and read old files. The mark therefore stays until Grant
// has recorded when the copy finished. It also stays after a failed Grant, even if the retry finds
// that the files are already copied.
func copyingFile(runDir, unit string) string {
	return filepath.Join(runDir, "materials-copying", unit)
}

// copying reports whether Grant began to copy the unit's files below runDir and has not finished.
func copying(runDir, unit string) (bool, error) {
	_, err := os.Stat(copyingFile(runDir, unit))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// MarkChanged records at as the time when the unit's granted files below runDir last changed. at is
// a time on CLOCK_MONOTONIC.
func MarkChanged(runDir, unit string, at time.Duration) error {
	path := changedFile(runDir, unit)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(path, []byte(strconv.FormatInt(at.Microseconds(), 10)), 0o600)
}

// Changed returns when Grant last finished changing the unit's files below runDir, or zero if it
// has not done so since boot. The time is on CLOCK_MONOTONIC, which does not jump when the wall
// clock is set. It has microsecond precision, like systemd's monotonic times.
func Changed(runDir, unit string) (time.Duration, error) {
	data, err := os.ReadFile(changedFile(runDir, unit))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	us, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", changedFile(runDir, unit), err)
	}
	return time.Duration(us) * time.Microsecond, nil
}

// monotonic returns the time on CLOCK_MONOTONIC.
func monotonic() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, err
	}
	return time.Duration(ts.Nano()), nil
}

// NodeFiles returns the node's own certificate chain and key as the pseudo-material Node. data has
// both in PEM, the form in which chalkd stores them.
func NodeFiles(data []byte) (Files, error) {
	cert, key, err := splitPEM(data)
	switch {
	case err != nil:
		return Files{}, fmt.Errorf("the node certificate: %w", err)
	case len(cert) == 0 || len(key) == 0:
		return Files{}, errors.New("the node certificate holds no certificate and key")
	}
	return Files{Type: Leaf, Cert: cert, Key: key}, nil
}

// Grant copies to each unit in grants the files of its materials from the materials below dir. The
// copies are at runDir/materials/<unit>/<material>.<file>, and only root can read them. The unit
// loads them with LoadCredential=material:<that directory>.
//
// A unit that is granted Node also gets the node's own certificate from node, which is only called
// for such a unit. Every granted unit gets a directory, even if the node has none of its materials,
// because systemd refuses to start a unit whose credential path is missing. The directory of a unit
// that is no longer granted is removed.
//
// Grant returns the units whose copies changed, in name order. Units read their credentials when
// they start, so the caller must restart them. Changed returns when a unit's copies last changed.
func Grant(runDir string, grants map[string][]string, dir string, node func() (Files, error)) (changed []string, err error) {
	want, err := grantFiles(grants, dir, node)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(runDir, "materials")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if _, ok := grants[e.Name()]; !ok {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return nil, err
			}
		}
	}
	for _, unit := range slices.Sorted(maps.Keys(want)) {
		gdir := GrantDir(runDir, unit)
		same, err := holdsFiles(gdir, want[unit])
		if err != nil {
			return nil, err
		}
		unfinished, err := copying(runDir, unit)
		if err != nil {
			return nil, err
		}
		if same && !unfinished {
			continue
		}
		if !same {
			// Set the mark before the files change. The unit is then pending until the copy has
			// finished, even if the copy is interrupted.
			if err := os.MkdirAll(filepath.Dir(copyingFile(runDir, unit)), 0o700); err != nil {
				return nil, err
			}
			if err := atomicfile.WriteFile(copyingFile(runDir, unit), nil, 0o600); err != nil {
				return nil, err
			}
			if err := syncFiles(gdir, want[unit]); err != nil {
				return nil, err
			}
		}
		// Record the time after the copy has finished. A unit that started earlier, even during the
		// copy, may have read the old files.
		now, err := monotonic()
		if err != nil {
			return nil, err
		}
		if err := MarkChanged(runDir, unit, now); err != nil {
			return nil, err
		}
		if err := os.Remove(copyingFile(runDir, unit)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		changed = append(changed, unit)
	}
	return changed, nil
}

// Stale returns the units in grants whose files below runDir are not up to date, in name order.
// Either the files differ from those that Grant would copy from the materials below dir now, for
// example because Grant was interrupted after the materials changed, or Grant has not finished
// copying them.
func Stale(runDir string, grants map[string][]string, dir string, node func() (Files, error)) ([]string, error) {
	want, err := grantFiles(grants, dir, node)
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, unit := range slices.Sorted(maps.Keys(want)) {
		same, err := holdsFiles(GrantDir(runDir, unit), want[unit])
		if err != nil {
			return nil, err
		}
		unfinished, err := copying(runDir, unit)
		if err != nil {
			return nil, err
		}
		if !same || unfinished {
			stale = append(stale, unit)
		}
	}
	return stale, nil
}

// grantFiles returns the files that Grant gives each unit in grants, by unit and file name. All are
// from one generation of the materials below dir.
func grantFiles(grants map[string][]string, dir string, node func() (Files, error)) (map[string]map[string][]byte, error) {
	held, err := Open(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	want := map[string]map[string][]byte{}
	for unit, names := range grants {
		if unit == "" || unit != filepath.Base(unit) || unit[0] == '.' {
			return nil, fmt.Errorf("the granted unit %q is no unit name", unit)
		}
		files := map[string][]byte{}
		for _, name := range names {
			var f Files
			var err error
			if name == Node {
				f, err = node()
			} else {
				f, err = held.Read(name)
			}
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for file, data := range f.files() {
				files[name+"."+file] = data
			}
		}
		want[unit] = files
	}
	return want, nil
}

// holdsFiles reports whether dir contains exactly files. It returns false if dir is missing.
func holdsFiles(dir string, files map[string][]byte) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || len(entries) != len(files) {
		return false, err
	}
	for _, e := range entries {
		want, ok := files[e.Name()]
		if !ok {
			return false, nil
		}
		have, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || !bytes.Equal(have, want) {
			return false, err
		}
	}
	return true, nil
}

// syncFiles makes dir contain exactly files.
func syncFiles(dir string, files map[string][]byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, keep := files[e.Name()]; !keep {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(dir, name)
		if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, files[name]) {
			continue
		}
		if err := atomicfile.Replace(path, files[name], 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Reader returns a function that reads delivered materials like Read reads those on a node.
func Reader(ms *nodev1.Materials) func(name string) (Files, error) {
	return func(name string) (Files, error) {
		for _, m := range ms.GetMaterials() {
			if m.GetName() == name {
				return FilesOf(m)
			}
		}
		return Files{}, fmt.Errorf("material %s: %w", name, fs.ErrNotExist)
	}
}
