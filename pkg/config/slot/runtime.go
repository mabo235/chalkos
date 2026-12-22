package slot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// WriteRuntime writes the config for the node's services below runDir. units maps each granted unit
// to its kinds.
//
//   - config/<group>/<Kind>/<name>.json contains the documents, readable by all. Secrets and
//     withheld kinds are left out. The directory is replaced as a whole, which removes files from
//     an earlier write.
//   - credentials/<unit>/<secret>.<key> contains the secret values of a granted unit, readable only
//     by root. The unit loads them with LoadCredential=secret:<dir>. Every granted unit gets its
//     directory, even an empty one, because systemd refuses to start a unit whose credential path
//     is missing.
//   - documents/<unit>/<Kind>.<name>.json contains the complete documents of the withheld kinds a
//     unit is granted, readable only by root. The unit loads them with
//     LoadCredential=document:<dir>.
func WriteRuntime(runDir string, docs []config.Document, schemas *schema.Schemas, units map[string][]string) error {
	creds, err := credentials(docs, schemas, units)
	if err != nil {
		return err
	}
	if err := replace(filepath.Join(runDir, "config"), func(tmp string) error {
		return writeDocuments(tmp, slices.DeleteFunc(slices.Clone(docs), func(d config.Document) bool {
			return schemas != nil && schemas.Withheld(d.APIVersion, d.Kind)
		}), false)
	}); err != nil {
		return err
	}
	root := filepath.Join(runDir, "credentials")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	for _, unit := range slices.Sorted(maps.Keys(creds)) {
		if err := syncFiles(filepath.Join(root, unit), creds[unit]); err != nil {
			return err
		}
	}
	withheld, err := withheldDocuments(docs, schemas, units)
	if err != nil {
		return err
	}
	if len(withheld) == 0 {
		return nil
	}
	root = filepath.Join(runDir, "documents")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	for _, unit := range slices.Sorted(maps.Keys(withheld)) {
		if err := syncFiles(filepath.Join(root, unit), withheld[unit]); err != nil {
			return err
		}
	}
	return nil
}

// withheldDocuments returns, by unit, the files with the documents of the withheld kinds it is
// granted, each named <Kind>.<name>.json. A unit that is granted a withheld kind without documents
// gets an empty entry. A unit that is granted no withheld kind has no entry.
func withheldDocuments(docs []config.Document, schemas *schema.Schemas, units map[string][]string) (map[string]map[string][]byte, error) {
	if schemas == nil {
		return nil, nil
	}
	withheld := map[string]bool{}
	for _, k := range schemas.Kinds() {
		withheld[k.Kind] = withheld[k.Kind] || k.Withheld
	}
	out := map[string]map[string][]byte{}
	for unit, kinds := range units {
		if !slices.ContainsFunc(kinds, func(k string) bool { return withheld[k] }) {
			continue
		}
		files := map[string][]byte{}
		for _, d := range docs {
			if !withheld[d.Kind] || !slices.Contains(kinds, d.Kind) {
				continue
			}
			data, err := json.Marshal(d.Object)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", d, err)
			}
			files[d.Kind+"."+d.Name+".json"] = append(data, '\n')
		}
		out[unit] = files
	}
	return out, nil
}

// ReadRuntime returns the documents that WriteRuntime wrote below runDir/config, ordered by
// apiVersion, kind and name. It returns none if there are none.
func ReadRuntime(runDir string) ([]config.Document, error) {
	root, err := filepath.EvalSymlinks(filepath.Join(runDir, "config"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readDocuments(root)
}

// credentials returns, by unit, the files with the values that the secretRefs of its kinds refer
// to.
func credentials(docs []config.Document, schemas *schema.Schemas, units map[string][]string) (map[string]map[string][]byte, error) {
	secrets := config.Documents(docs).Secrets()
	out := map[string]map[string][]byte{}
	for unit, kinds := range units {
		if !validName(unit) {
			return nil, fmt.Errorf("the granted unit %q is no unit name", unit)
		}
		files := map[string][]byte{}
		for _, d := range docs {
			if d.IsSecret() || !slices.Contains(kinds, d.Kind) {
				continue
			}
			for _, r := range config.Refs(d, schemas) {
				ref, ok := r.Secret()
				if !ok {
					continue
				}
				if err := config.CheckCredential(ref); err != nil {
					return nil, fmt.Errorf("%s: %w", d, err)
				}
				v, ok := secrets.Lookup(ref)
				if !ok {
					return nil, fmt.Errorf("%s names key %q of Secret %q, which the config does not hold", d, ref.Key, ref.Name)
				}
				files[config.CredentialFile(ref)] = []byte(v)
			}
		}
		out[unit] = files
	}
	return out, nil
}

// syncFiles makes dir contain exactly files, each readable only by root. The files are replaced one
// by one, not as a set. That is safe because a unit reads its credentials when it starts, and it is
// restarted after this.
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
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := atomicfile.Replace(filepath.Join(dir, name), files[name], 0o600); err != nil {
			return err
		}
	}
	return nil
}

// CredentialSecrets reads secret values from dir, a unit's $CREDENTIALS_DIRECTORY. A reference that
// is not a valid credential file name, for example because it contains /, has no value. A reference
// can therefore never read a file outside dir.
func CredentialSecrets(dir string) func(config.SecretRef) (string, bool) {
	return func(ref config.SecretRef) (string, bool) {
		if dir == "" || config.CheckCredential(ref) != nil {
			return "", false
		}
		data, err := os.ReadFile(filepath.Join(dir, config.CredentialPrefix+"_"+config.CredentialFile(ref)))
		return string(data), err == nil
	}
}
