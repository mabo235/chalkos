package ociimage

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// Contract describes which config an image accepts and how it lays out a disk. It has the image's
// metadata.json, the JSON Schemas of its kinds, and its repart definitions of the system region,
// the latter two by file name.
//
// A flavored image may also have its flavor's facts (flavor-facts.json), its orchestration
// descriptor (orchestration.json), its hook table (hooks.json) and its flavor's material
// declarations (secrets.json). Each is nil if missing.
type Contract struct {
	Metadata      []byte
	Schemas       map[string][]byte
	Definitions   map[string][]byte
	FlavorFacts   []byte
	Orchestration []byte
	Hooks         []byte
	Secrets       []byte
}

// The optional files in the contract's root directory.
const (
	flavorFactsFile   = "flavor-facts.json"
	orchestrationFile = "orchestration.json"
	hooksFile         = "hooks.json"
	secretsFile       = "secrets.json"
)

// optional returns pointers to the contract's optional files, by file name.
func (c *Contract) optional() map[string]*[]byte {
	return map[string]*[]byte{flavorFactsFile: &c.FlavorFacts, orchestrationFile: &c.Orchestration, hooksFile: &c.Hooks, secretsFile: &c.Secrets}
}

// maxContract is the largest contract layer that ReadContract reads. Real ones are a few hundred
// KiB.
const maxContract = 16 << 20

// ReadContractDir reads the contract from an image directory made by nix build: metadata.json,
// schemas/*.json, repart.d/*.conf, and if present flavor-facts.json, orchestration.json, hooks.json
// and secrets.json.
func ReadContractDir(dir string) (Contract, error) {
	var c Contract
	var err error
	if c.Metadata, err = os.ReadFile(filepath.Join(dir, "metadata.json")); err != nil {
		return Contract{}, err
	}
	for name, to := range c.optional() {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Contract{}, err
		}
		*to = data
	}
	if c.Schemas, err = readFiles(filepath.Join(dir, "schemas"), "*.json"); err != nil {
		return Contract{}, err
	}
	if c.Definitions, err = readFiles(filepath.Join(dir, "repart.d"), "*.conf"); err != nil {
		return Contract{}, err
	}
	if err := c.check(); err != nil {
		return Contract{}, fmt.Errorf("%s: %w", dir, err)
	}
	return c, nil
}

// checkDeclared compares the decoded contract with the files that Nix declared. Like
// ReadContractDir, it deliberately ignores directory entries outside the contract.
func (c Contract) checkDeclared(declared map[string]string) error {
	if len(declared) == 0 {
		return nil
	}
	files := c.Files()
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		option := fmt.Sprintf("chalkos.imageDirectory.contractFiles.%q", name)
		data, ok := files[name]
		if !ok {
			return fmt.Errorf("%s is missing from the OCI contract", option)
		}
		source, err := os.Open(declared[name])
		if err != nil {
			return fmt.Errorf("%s: %w", option, err)
		}
		// Reading one extra byte detects a longer source without reading a file of unlimited size.
		want, _, err := v1.SHA256(io.LimitReader(source, int64(len(data))+1))
		source.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", option, err)
		}
		got, _, _ := v1.SHA256(bytes.NewReader(data))
		if got != want {
			return fmt.Errorf("%s differs from the OCI contract", option)
		}
	}
	return nil
}

// readFiles reads the files in dir whose names match pattern, by name. It returns none if dir does
// not exist.
func readFiles(dir, pattern string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		ok, err := filepath.Match(pattern, e.Name())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files[e.Name()] = data
	}
	return files, nil
}

// check refuses a contract without metadata.json or schemas. A node image's contract also needs
// repart definitions, which the Resolve method of DiskFormat checks.
func (c Contract) check() error {
	switch {
	case len(c.Metadata) == 0:
		return errors.New("the contract has no metadata.json")
	case len(c.Schemas) == 0:
		return errors.New("the contract has no schemas/*.json")
	}
	return nil
}

// Tar returns the contract layer as a tar with metadata.json, the optional files that are present,
// schemas/ and repart.d/, in name order. All entries are regular files with mode 0644, owner 0:0
// and the epoch as modification time, so the same contract always gives the same layer.
func (c Contract) Tar() ([]byte, error) {
	files := c.Files()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		h := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(files[name])), ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}
		if err := w.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := w.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Files returns the contract's files by their path in the layer and in an image directory: the root
// files, schemas/<name> and repart.d/<name>.
func (c Contract) Files() map[string][]byte {
	files := c.rootFiles()
	for name, data := range c.Schemas {
		files["schemas/"+name] = data
	}
	for name, data := range c.Definitions {
		files["repart.d/"+name] = data
	}
	return files
}

// rootFiles returns the files in the contract's root directory by name: metadata.json and the
// optional files that are present.
func (c Contract) rootFiles() map[string][]byte {
	files := map[string][]byte{"metadata.json": c.Metadata}
	for name, data := range c.optional() {
		if *data != nil {
			files[name] = *data
		}
	}
	return files
}

// ParseContract parses a contract layer. It skips directories and files that do not belong to the
// contract. It refuses links, other special files and duplicate names.
func ParseContract(r io.Reader) (Contract, error) {
	c := Contract{Schemas: map[string][]byte{}, Definitions: map[string][]byte{}}
	var haveMetadata bool
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Contract{}, fmt.Errorf("the contract layer: %w", err)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
		default:
			return Contract{}, fmt.Errorf("the contract layer holds %s, which is no regular file", h.Name)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return Contract{}, fmt.Errorf("the contract layer: %w", err)
		}
		dir, base := path.Split(path.Clean(h.Name))
		switch {
		case dir == "" && base == "metadata.json":
			if haveMetadata {
				return Contract{}, fmt.Errorf("the contract layer holds %s twice", base)
			}
			haveMetadata = true
			c.Metadata = data
		case dir == "" && c.optional()[base] != nil:
			to := c.optional()[base]
			if *to != nil {
				return Contract{}, fmt.Errorf("the contract layer holds %s twice", base)
			}
			*to = data
		case dir == "schemas/" && path.Ext(base) == ".json":
			if _, dup := c.Schemas[base]; dup {
				return Contract{}, fmt.Errorf("the contract layer holds %s twice", dir+base)
			}
			c.Schemas[base] = data
		case dir == "repart.d/" && path.Ext(base) == ".conf":
			if _, dup := c.Definitions[base]; dup {
				return Contract{}, fmt.Errorf("the contract layer holds %s twice", dir+base)
			}
			c.Definitions[base] = data
		}
	}
	if err := c.check(); err != nil {
		return Contract{}, err
	}
	return c, nil
}

// ReadContract reads the contract layer of a chalkos image.
//
//   - It refuses a layer whose descriptor gives a size above the limit, before reading it.
//   - It reads a smaller layer to its end and checks its digest and size before parsing it. Parsing
//     directly from the layer's reader would accept a tampered layer: go-containerregistry checks a
//     remote blob's digest only at the end of the stream, the blob store of an OCI layout does not
//     check it at all, and archive/tar stops at its end-of-archive marker.
func ReadContract(img v1.Image) (Contract, error) {
	m, err := img.Manifest()
	if err != nil {
		return Contract{}, err
	}
	d, err := find(m, ContractType)
	if err != nil {
		return Contract{}, err
	}
	if d.Size > maxContract {
		return Contract{}, fmt.Errorf("its contract layer is %d bytes, more than the %d a contract may be", d.Size, maxContract)
	}
	l, err := img.LayerByDigest(d.Digest)
	if err != nil {
		return Contract{}, err
	}
	rc, err := l.Compressed()
	if err != nil {
		return Contract{}, err
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxContract+1))
	if cerr := rc.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Contract{}, fmt.Errorf("its contract layer: %w", err)
	}
	if int64(len(data)) > maxContract {
		return Contract{}, fmt.Errorf("its contract layer is more than the %d bytes a contract may be", maxContract)
	}
	if err := checkBlobDigest(data, d.Digest, d.Size); err != nil {
		return Contract{}, fmt.Errorf("its contract layer %w", err)
	}
	return ParseContract(bytes.NewReader(data))
}
