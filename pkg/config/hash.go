package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Hash returns the hex SHA-256 of the redacted documents in canonical order. Numbers are hashed as
// FromObject keeps them, so 1 and 1.0 have the same hash while 1.5 and 1.50 differ. Clients hash
// before chalkd fills in defaults, so the hash depends only on the operator's files.
func Hash(docs []Document) (string, error) {
	return Redact(docs).hash()
}

// hash returns the lower-case hex SHA-256 of the documents as one JSON array, ordered by
// apiVersion, kind and name. encoding/json writes map keys sorted.
func (r Redacted) hash() (string, error) {
	sorted := slices.Clone(r.docs)
	SortDocuments(sorted)
	objects := make([]any, len(sorted))
	for i, d := range sorted {
		objects[i] = d.Object
	}
	c, err := json.Marshal(objects)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(c)
	return hex.EncodeToString(sum[:]), nil
}

// KindHashes returns a hash for each kind, by kind name. It covers the documents of the kind and
// the Secrets they reference, so it changes when a referenced Secret does. Secrets have no entry of
// their own.
func KindHashes(docs Redacted, schemas *schema.Schemas) (map[string]string, error) {
	secrets := map[string]Document{}
	byKind := map[string]Documents{}
	for _, d := range docs.docs {
		if d.IsSecret() {
			secrets[d.Name] = d
			continue
		}
		byKind[d.Kind] = append(byKind[d.Kind], d)
	}
	out := make(map[string]string, len(byKind))
	for kind, kindDocs := range byKind {
		input := slices.Clone(kindDocs)
		referenced := map[string]bool{}
		for _, d := range kindDocs {
			for _, r := range Refs(d, schemas) {
				ref, ok := r.Secret()
				if !ok {
					continue
				}
				if sd, ok := secrets[ref.Name]; ok && !referenced[ref.Name] {
					referenced[ref.Name] = true
					input = append(input, sd)
				}
			}
		}
		h, err := Redacted{docs: input}.hash()
		if err != nil {
			return nil, err
		}
		out[kind] = h
	}
	return out, nil
}
