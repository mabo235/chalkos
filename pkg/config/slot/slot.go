// Package slot keeps a node's config on STATE, with one slot per image, and writes it for the
// node's services. They find the documents below /run/chalkos/config. Each unit that reads config
// kinds also gets the secret values those kinds reference, as files that systemd loads as the
// unit's credentials.
package slot

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
)

// Stored is the config in an image's slot on STATE.
type Stored struct {
	// Delivered are the documents as they were delivered, including Secrets. A later config is
	// compared with them.
	Delivered config.Documents
	// Documents are the same documents with the image's schema defaults filled in. The node's
	// services read these.
	Documents config.Documents
	// Version is the config.Hash of the delivered documents.
	Version string
	// Identity is the node's identity as JSON, translated from the documents for the slot's image.
	// The boot applies it.
	Identity []byte
}

const (
	versionFile  = "version"
	identityFile = "identity.json"
	secretsDir   = "secrets"
	deliveredDir = "delivered"
	documentsDir = "documents"
)

// previousSuffix is the suffix of the link beside a slot that points to the slot's previous config.
const previousSuffix = ".previous"

// Previous returns the path of the link beside the slot dir that points to its previous config,
// such as /state/config/.<root hash>.previous. That config is the one WriteKeepingPrevious last
// replaced. Read and Version accept the link like a slot. It does not exist if the slot has no
// previous config.
func Previous(dir string) string {
	return filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+previousSuffix)
}

// Pending returns the slot below root for config that is delivered for the next image before an
// upgrade installs it. It is written and read like a slot, but has no defaults and no identity. Its
// name is not a root hash, so List and Retire ignore it.
func Pending(root string) string {
	return filepath.Join(root, "pending")
}

// Written returns when the config in the slot dir was written. This is the modification time of its
// version file, which every write creates anew. The result is false if the slot is empty.
func Written(dir string) (time.Time, bool, error) {
	info, err := os.Stat(filepath.Join(dir, versionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return info.ModTime(), true, nil
}

// Dir returns the slot below root, such as /state/config, for the image whose store has the given
// root hash.
func Dir(root string, rootHash []byte) string {
	return filepath.Join(root, hex.EncodeToString(rootHash))
}

// List returns the root hashes of the slots below root, in order. It returns none if root does not
// exist.
func List(root string) ([][]byte, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var hashes [][]byte
	for _, e := range entries {
		if h, ok := slotHash(e.Name()); ok && e.Type()&fs.ModeSymlink != 0 {
			hashes = append(hashes, h)
		}
	}
	slices.SortFunc(hashes, bytes.Compare)
	return hashes, nil
}

// slotHash returns the root hash in a slot's name, or false if the name is not a root hash.
func slotHash(name string) ([]byte, bool) {
	h, err := hex.DecodeString(name)
	return h, err == nil && len(h) > 0 && name == hex.EncodeToString(h)
}

// Retire removes every slot below root except those in keep, using Remove.
func Retire(root string, keep [][]byte) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, e := range entries {
		// A slot's link is named by its hash. Its other entries start with a dot and the hash,
		// followed by "-" for its directories, ".link" for the links made during a replace, or
		// ".previous" for the link to its previous config.
		name, _, _ := strings.Cut(strings.TrimPrefix(e.Name(), "."), "-")
		name = strings.TrimSuffix(strings.TrimSuffix(name, ".link"), previousSuffix)
		if _, ok := slotHash(name); ok {
			names[name] = true
		}
	}
	for _, k := range keep {
		delete(names, hex.EncodeToString(k))
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := Remove(filepath.Join(root, name)); err != nil {
			return err
		}
	}
	return atomicfile.SyncDir(root)
}

// Remove removes the slot dir with its previous config and anything interrupted writes left. It
// removes the links before their directories, so a reader finds either the whole slot or none. It
// is not an error if the slot does not exist. A directory in place of the link is refused.
func Remove(dir string) error {
	root := filepath.Dir(dir)
	if err := checkLink(dir); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(filepath.Join(root, "."+filepath.Base(dir)+".link")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := removeLink(Previous(dir)); err != nil {
		return err
	}
	// Sync the removal of the links before removing their directories, so that a power cut never
	// leaves a link to a removed directory.
	if err := atomicfile.SyncDir(root); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return removeStale(dir)
}

// Write replaces the slot dir, such as /state/config/<root hash>, as a whole. The slot then has no
// previous config. It contains:
//
//   - delivered/ and documents/: the documents without and with defaults, each as
//     <group>/<Kind>/<name>.json. Secrets are in secrets/<name>.json, readable only by root.
//   - identity.json: the identity, readable only by root.
//   - version: the version.
//
// If Write fails after the slot's link moved, it returns a ReplacedError; the slot then contains s.
func Write(dir string, s Stored) error {
	if err := checkLink(dir); err != nil {
		return err
	}
	if err := removeLink(Previous(dir)); err != nil {
		return err
	}
	return replace(dir, fill(s))
}

// WriteKeepingPrevious writes s like Write, but keeps the config that the slot contained as its
// previous config. Only one previous config is kept. Writing the version the slot already contains
// does not change the previous config. An empty slot is written as by Write.
//
// The order of steps protects against a power cut. The new config is written to disk first, then
// the previous link is renamed and synced, then the slot's link moves. A directory is removed only
// once no link points to it. After a power cut, the previous link therefore points either to the
// earlier previous config or to the config the slot still contains.
//
// If it fails after the slot's link moved, it returns a ReplacedError, like Write.
func WriteKeepingPrevious(dir string, s Stored) error {
	prev := Previous(dir)
	if err := checkLink(dir); err != nil {
		return err
	}
	if err := checkLink(prev); err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return Write(dir, s)
	} else if err != nil {
		return err
	}
	held, err := os.Readlink(dir)
	if err != nil {
		return err
	}
	version, err := Version(dir)
	if err != nil {
		return err
	}
	kept, err := os.Readlink(prev)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if version == s.Version {
		if kept == "" {
			return replace(dir, fill(s))
		}
		return replace(dir, fill(s), filepath.Join(filepath.Dir(dir), kept))
	}
	// Move the previous link only after the new config is complete and on disk, so that a failed
	// write keeps the previous config. After a power cut between this rename and that of the slot's
	// link, both links point to the held config. Callers treat that as having no previous config.
	moved := false
	err = replaceAfter(dir, fill(s), func() error {
		moved = true
		return relink(prev, held)
	}, filepath.Join(filepath.Dir(dir), held))
	if err == nil || !moved {
		return err
	}
	// If the slot's link still points to the held config, restore the previous link to its old
	// target. That target still exists, because only a successful replace removes it.
	if now, rerr := os.Readlink(dir); rerr != nil || now != held {
		return err
	}
	restore := func() error { return removeLink(prev) }
	if kept != "" {
		restore = func() error { return relink(prev, kept) }
	}
	if rerr := restore(); rerr != nil {
		return errors.Join(err, fmt.Errorf("keep the previous config: %w", rerr))
	}
	return err
}

// RestorePrevious swaps the config of the slot dir with its previous config by swapping the two
// links. The slot's link moves first. After a power cut both links therefore point to the restored
// config, which callers treat as having no previous config. The next write may then remove the
// config that the slot contained before, but never the restored one.
func RestorePrevious(dir string) error {
	prev := Previous(dir)
	if err := checkLink(dir); err != nil {
		return err
	}
	if err := checkLink(prev); err != nil {
		return err
	}
	held, err := os.Readlink(dir)
	if err != nil {
		return err
	}
	kept, err := os.Readlink(prev)
	if errors.Is(err, fs.ErrNotExist) || err == nil && kept == held {
		return fmt.Errorf("%s keeps no previous config", dir)
	}
	if err != nil {
		return err
	}
	// If the previous link's target is gone, the slot's link would dangle after the swap.
	_, err = os.Stat(prev)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s's previous config %s is gone: %w", dir, kept, err)
	case err != nil:
		return fmt.Errorf("%s's previous config %s cannot be read: %w", dir, kept, err)
	}
	if err := relinkVia(dir, filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+".link"), kept); err != nil {
		return err
	}
	return relink(prev, held)
}

// fill fills a new slot's directory with s. Only root can read the slot, because it contains
// documents of kinds that are withheld from the node's services. The services read the copy from
// WriteRuntime. The withheld documents cannot be left out here, because the writer may not have the
// schemas of the slot's image, which declare those kinds.
func fill(s Stored) func(tmp string) error {
	return func(tmp string) error {
		if err := os.Chmod(tmp, 0o700); err != nil {
			return err
		}
		for _, tree := range []struct {
			dir  string
			docs []config.Document
		}{{deliveredDir, s.Delivered}, {documentsDir, s.Documents}} {
			root := filepath.Join(tmp, tree.dir)
			if err := os.Mkdir(root, 0o755); err != nil {
				return err
			}
			if err := writeDocuments(root, tree.docs, true); err != nil {
				return err
			}
		}
		if err := atomicfile.Replace(filepath.Join(tmp, identityFile), s.Identity, 0o600); err != nil {
			return err
		}
		return atomicfile.Replace(filepath.Join(tmp, versionFile), []byte(s.Version+"\n"), 0o644)
	}
}

// relink points link to target, a name in link's directory, with a relative symbolic link. It uses
// a single rename and then syncs the directory.
func relink(link, target string) error {
	return relinkVia(link, link+".link", target)
}

// relinkVia is relink with tmp as the temporary name of the new link.
func relinkVia(link, tmp, target string) error {
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(link))
}

// removeLink removes link and the temporary link of an interrupted relink, after checkLink.
func removeLink(link string) error {
	if err := checkLink(link); err != nil {
		return err
	}
	for _, p := range []string{link, link + ".link"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Read returns the config in the slot dir, with its documents ordered by apiVersion, kind and name.
// found is false if there is none.
func Read(dir string) (s Stored, found bool, err error) {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return Stored{}, false, nil
	} else if err != nil {
		return Stored{}, false, err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Stored{}, false, err
	}
	if s.Version, err = Version(root); err != nil {
		return Stored{}, false, err
	}
	if s.Identity, err = os.ReadFile(filepath.Join(root, identityFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Stored{}, false, err
	}
	if s.Delivered, err = readDocuments(filepath.Join(root, deliveredDir)); err != nil {
		return Stored{}, false, err
	}
	if s.Documents, err = readDocuments(filepath.Join(root, documentsDir)); err != nil {
		return Stored{}, false, err
	}
	return s, true, nil
}

// readDocuments reads the documents that writeDocuments wrote below root, ordered by apiVersion,
// kind and name. It returns none if root does not exist.
func readDocuments(root string) ([]config.Document, error) {
	var docs []config.Document
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			return nil
		}
		d, err := readDocument(path)
		if err != nil {
			return err
		}
		docs = append(docs, d)
		return nil
	})
	if err != nil {
		return nil, err
	}
	config.SortDocuments(docs)
	return docs, nil
}

// Version returns the version of the config in dir, or "" if there is none.
func Version(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, versionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// PreviousVersion returns the version of the slot dir's previous config, or "" if there is none. If
// a write was interrupted between moving the previous link and the slot's link, both point to the
// same config. That does not count as a previous config.
func PreviousVersion(dir string) (string, error) {
	running, err := Version(dir)
	if err != nil {
		return "", err
	}
	previous, err := Version(Previous(dir))
	if err != nil || previous == running {
		return "", err
	}
	return previous, nil
}

// ReadPrevious reads the slot dir's previous config like Read. found is false if PreviousVersion
// finds none.
func ReadPrevious(dir string) (s Stored, found bool, err error) {
	if v, err := PreviousVersion(dir); err != nil || v == "" {
		return Stored{}, false, err
	}
	return Read(Previous(dir))
}

// replace fills a new directory next to dir, points the link dir to it and removes older
// directories except those in keep. Renaming a link over another is atomic, so a reader or a power
// cut finds either the old or the new config complete. The link is relative, so it resolves
// wherever STATE is mounted.
func replace(dir string, fill func(tmp string) error, keep ...string) error {
	return replaceAfter(dir, fill, nil, keep...)
}

// ReplacedError is returned by a write that failed after the slot's link moved. The slot contains
// the new config. Err is the later failure, such as syncing the slots' directory or removing old
// directories.
type ReplacedError = atomicfile.ReplacedError

// replaceAfter is replace with a hook: if filled is not nil, it is called once the new config is on
// disk and before dir's link moves. If filled fails, dir does not change.
func replaceAfter(dir string, fill func(tmp string) error, filled func() error, keep ...string) error {
	parent, base := filepath.Dir(dir), filepath.Base(dir)
	if err := atomicfile.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if err := checkLink(dir); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "."+base+"-")
	if err != nil {
		return err
	}
	if err := fillDir(tmp, fill); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if filled != nil {
		if err := filled(); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	link := filepath.Join(parent, "."+base+".link")
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Symlink(filepath.Base(tmp), link); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(link, dir); err != nil {
		os.Remove(link)
		os.RemoveAll(tmp)
		return err
	}
	if err := atomicfile.SyncDir(parent); err != nil {
		return &ReplacedError{Err: err}
	}
	if err := removeStale(dir, append(keep, tmp)...); err != nil {
		return &ReplacedError{Err: err}
	}
	return nil
}

// removeStale removes the directories next to dir that earlier or interrupted writes left, except
// those in keep.
func removeStale(dir string, keep ...string) error {
	stale, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+"-*"))
	if err != nil {
		return err
	}
	for _, p := range stale {
		if !slices.Contains(keep, p) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkLink fails if dir exists but is not a symbolic link. This package only creates links there,
// so it must not replace or remove anything else.
func checkLink(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return nil
	case info.IsDir():
		return fmt.Errorf("%s is a directory, not a config link", dir)
	default:
		return fmt.Errorf("%s is not a config link", dir)
	}
}

// fillDir makes tmp readable by all, fills it and syncs every directory in it, including tmp. The
// new config is then on disk before a link points to it.
func fillDir(tmp string, fill func(string) error) error {
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := fill(tmp); err != nil {
		return err
	}
	return filepath.WalkDir(tmp, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return err
		}
		return atomicfile.SyncDir(path)
	})
}

// writeDocuments writes each document as JSON below root: Secrets to secrets/<name>.json, all
// others to <group>/<Kind>/<name>.json. stored is true for the config kept on STATE. If it is
// false, for the copy for the node's services, Secrets are left out.
func writeDocuments(root string, docs []config.Document, stored bool) error {
	for _, d := range docs {
		group, _, _ := strings.Cut(d.APIVersion, "/")
		for _, part := range []string{group, d.Kind, d.Name} {
			if !validName(part) {
				return fmt.Errorf("%s cannot be stored: %q is no file name", d, part)
			}
		}
		data, err := json.Marshal(d.Object)
		if err != nil {
			return fmt.Errorf("%s: %w", d, err)
		}
		data = append(data, '\n')
		if d.IsSecret() {
			if !stored {
				continue
			}
			dir := filepath.Join(root, secretsDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			if err := atomicfile.Replace(filepath.Join(dir, d.Name+".json"), data, 0o600); err != nil {
				return err
			}
			continue
		}
		if err := atomicfile.Replace(filepath.Join(root, group, d.Kind, d.Name+".json"), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// readDocument reads a document from a slot's JSON file.
func readDocument(path string) (config.Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config.Document{}, err
	}
	d, err := config.FromJSON(data)
	if err != nil {
		return config.Document{}, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// validName reports whether s can be used as a single path element. Hidden names are not valid,
// because this package uses them itself.
func validName(s string) bool {
	return s != "" && !strings.HasPrefix(s, ".") && !strings.ContainsAny(s, "/\x00") && len(s) <= 255
}
