package outputs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// State shows whether an output changed. It has the hash of the output's files, and the hash of the
// Secret values that its input documents reference. A service reads those as credentials, not from
// the files.
type State struct {
	Files   string `json:"files"`
	Secrets string `json:"secrets"`
}

// secrets hashes the Secret values that the output's input documents reference. It returns "" if
// they reference none. The redacted values are already hashes and are used as they are. A key
// missing from the Secret counts as an empty value.
func (d Definition) secrets(in Input) string {
	secrets := in.Documents.Documents().Secrets()
	var lines []string
	for _, doc := range in.of(d.Inputs) {
		for _, r := range config.Refs(doc, in.Schemas) {
			ref, isKey := r.Secret()
			if !isKey {
				continue
			}
			v, ok := secrets.Lookup(ref)
			if !ok {
				sum := sha256.Sum256([]byte(v))
				v = hex.EncodeToString(sum[:])
			}
			lines = append(lines, ref.Name+"\x00"+ref.Key+"\x00"+v)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// Live returns the state of the output that the node serves now, before a delivery replaces it. The
// hash of the files is empty if dir does not exist. The Secrets come from in.
func Live(d Definition, in Input) (State, error) {
	files, err := hashDir(d.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		files, err = "", nil
	}
	if err != nil {
		return State{}, err
	}
	return State{Files: files, Secrets: d.secrets(in)}, nil
}

// hashDir hashes the names and contents of the regular files below dir.
func hashDir(dir string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		content := sha256.New()
		if _, err := io.Copy(content, f); err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%x\n", rel, content.Sum(nil))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
