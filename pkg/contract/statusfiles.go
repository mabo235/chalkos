package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// StatusFilesFile lists certificates and trusted keys that a node reports in Status besides its
// own. They are read from files of its services.
const StatusFilesFile = "status-files.json"

// StatusFiles are the services' files with certificates and trusted keys that a node reports in
// Status, by the names under which they are declared.
type StatusFiles struct {
	Certificates map[string]CertificateFile `json:"certificates,omitempty"`
	Trusts       map[string]TrustFiles      `json:"trusts,omitempty"`
}

// CertificateFile is a certificate of a service, the first one in a PEM file.
type CertificateFile struct {
	File string `json:"file"`
	// Optional leaves the certificate out of Status while the file is missing, for example before
	// the service has first written it. Otherwise Status reports the missing file as a problem.
	Optional bool `json:"optional,omitempty"`
}

// TrustFiles are PEM files with the certificates and public keys that a service trusts.
type TrustFiles struct {
	Files []string `json:"files"`
	// IssuingLeaf is an optional certificate that was issued by one of them. It shows which of them
	// the service currently issues with.
	IssuingLeaf string `json:"issuingLeaf,omitempty"`
}

// Names that a node uses in Status for its own certificates and trusted values. The prefixes are
// those of its materials and leaves.
var (
	reservedStatusNames    = []string{"node", "cluster CA", "node issuer"}
	reservedStatusPrefixes = []string{"material ", "leaf "}
)

// readStatusFiles reads file. It refuses unknown fields, reserved names and relative paths. A
// missing file declares nothing.
func readStatusFiles(file string) (StatusFiles, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return StatusFiles{}, nil
	}
	if err != nil {
		return StatusFiles{}, err
	}
	var f StatusFiles
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return StatusFiles{}, fmt.Errorf("%s: %w", file, err)
	}
	var errs []error
	check := func(what, name string, paths ...string) {
		if slices.Contains(reservedStatusNames, name) || slices.ContainsFunc(reservedStatusPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			errs = append(errs, fmt.Errorf("%s %q: the name is the node's own", what, name))
		}
		for _, p := range paths {
			if !filepath.IsAbs(p) {
				errs = append(errs, fmt.Errorf("%s %s: %q is no absolute path", what, name, p))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(f.Certificates)) {
		check("certificate", name, f.Certificates[name].File)
	}
	for _, name := range slices.Sorted(maps.Keys(f.Trusts)) {
		t := f.Trusts[name]
		paths := t.Files
		if len(paths) == 0 {
			errs = append(errs, fmt.Errorf("trust %s: it names no file", name))
		}
		if t.IssuingLeaf != "" {
			paths = append(slices.Clone(paths), t.IssuingLeaf)
		}
		check("trust", name, paths...)
	}
	if err := errors.Join(errs...); err != nil {
		return StatusFiles{}, fmt.Errorf("%s: %w", file, err)
	}
	return f, nil
}
