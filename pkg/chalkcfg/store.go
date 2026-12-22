// Package chalkcfg is the command that prints a node's config documents. chalkd writes them below
// /run/chalkos/config for the node's services.
package chalkcfg

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// store has the directories that chalkcfg reads:
//
//   - run: chalkd writes the node's documents below it, with slot.WriteRuntime;
//   - schemas: the image's schemas. Their names tell a declared kind without documents from an
//     unknown kind, and their contents say whether a kind is withheld;
//   - credentials: the credentials of the unit chalkcfg runs in, with the documents of the withheld
//     kinds it is granted. It is empty outside a unit with credentials.
type store struct {
	run, schemas, credentials string
}

// node is the result of reading a store: the kinds by name and the documents.
type node struct {
	kinds map[string]*kindInfo
	docs  config.Documents
}

// kindInfo is what chalkcfg knows about a kind on the node: its groups, its number of documents,
// whether one of its schemas declares it withheld, and whether the unit's credentials contain
// documents of it. There is only one group unless /run was tampered with.
type kindInfo struct {
	groups    []string
	documents int
	withheld  bool
	granted   bool
}

// secretKind is the kind whose documents chalkcfg never prints.
const secretKind = "Secret"

// read reads the declared kinds and the node's documents. chalkd replaces the config by pointing
// the link /run/chalkos/config at a new directory. slot.ReadRuntime resolves that link once, so all
// documents come from the same config. Documents of withheld kinds are only read from the unit's
// credentials. Every command reads every document, so one file that does not decode fails them all.
func (s store) read() (node, error) {
	runtime, err := slot.ReadRuntime(s.run)
	if err != nil {
		return node{}, err
	}
	n := node{kinds: map[string]*kindInfo{}}
	add := func(apiVersion, kind string) *kindInfo {
		k := n.kinds[kind]
		if k == nil {
			k = &kindInfo{}
			n.kinds[kind] = k
		}
		if g := groupOf(apiVersion); !slices.Contains(k.groups, g) {
			k.groups = append(k.groups, g)
			slices.Sort(k.groups)
		}
		return k
	}
	// Tests may run without schemas.
	declared, err := schema.KindsInDir(s.schemas)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return node{}, err
	}
	for _, d := range declared {
		withheld, err := withheldSchema(filepath.Join(s.schemas, schema.FileName(d)))
		if err != nil {
			return node{}, err
		}
		k := add(d.APIVersion, d.Kind)
		k.withheld = k.withheld || withheld
	}
	// Ignore any file of a withheld kind below /run. Only the unit's credentials may provide one.
	for _, d := range runtime {
		if k := n.kinds[d.Kind]; k == nil || !k.withheld {
			n.docs = append(n.docs, d)
		}
	}
	granted, err := s.grantedDocuments()
	if err != nil {
		return node{}, err
	}
	for _, d := range granted {
		if k := n.kinds[d.Kind]; k != nil && k.withheld {
			k.granted = true
			n.docs = append(n.docs, d)
		}
	}
	for _, d := range n.docs {
		add(d.APIVersion, d.Kind).documents++
	}
	return n, nil
}

// grantedDocuments returns the documents of withheld kinds from the unit's credentials. chalkd
// writes each to a credential document_<Kind>.<name>.json.
func (s store) grantedDocuments() ([]config.Document, error) {
	if s.credentials == "" {
		return nil, nil
	}
	files, err := filepath.Glob(filepath.Join(s.credentials, "document_*.json"))
	if err != nil {
		return nil, err
	}
	var docs []config.Document
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		docs = append(docs, config.FromObject(obj))
	}
	return docs, nil
}

// groupOf returns the group part of apiVersion.
func groupOf(apiVersion string) string {
	g, _, _ := strings.Cut(apiVersion, "/")
	return g
}

// group returns the group of the kind with this name.
func (n node) group(kind string) (string, error) {
	if kind == secretKind {
		return "", errors.New("Secrets are never printed: a service gets the values its kinds reference as the systemd credentials secret_<secret>.<key>")
	}
	if k, ok := n.kinds[kind]; ok && k.withheld && !k.granted {
		return "", fmt.Errorf("%s documents are printed only in a unit granted the kind: the image withholds them from the node's config, and a granted unit gets them as its credentials document_%s.<name>.json", kind, kind)
	}
	kinds := maps.Clone(n.kinds)
	maps.DeleteFunc(kinds, withheldKind)
	k, ok := kinds[kind]
	if !ok {
		return "", fmt.Errorf("the image declares no kind %s; it declares %s", kind, strings.Join(slices.Sorted(maps.Keys(kinds)), ", "))
	}
	if len(k.groups) > 1 {
		return "", fmt.Errorf("the kind %s is in more than one group (%s), and chalkcfg names kinds by their names alone", kind, strings.Join(k.groups, ", "))
	}
	return k.groups[0], nil
}

// documents returns the node's document of a kind with the given name. For an empty name it returns
// all documents of the kind in name order. It is no error if the node has no documents of a
// declared kind.
func (n node) documents(kind, name string) ([]config.Document, error) {
	g, err := n.group(kind)
	if err != nil {
		return nil, err
	}
	var docs []config.Document
	for _, d := range n.docs {
		if d.Kind == kind && groupOf(d.APIVersion) == g && (name == "" || d.Name == name) {
			docs = append(docs, d)
		}
	}
	if name != "" && len(docs) == 0 {
		return nil, fmt.Errorf("the node has no %s named %q", kind, name)
	}
	return docs, nil
}

// withheldKind reports whether kind is Secret or is withheld from the unit chalkcfg runs in. Its
// signature fits maps.DeleteFunc on the kinds by name.
func withheldKind(kind string, k *kindInfo) bool {
	return kind == secretKind || k.withheld && !k.granted
}

// withheldSchema reports whether the schema at path declares its kind withheld, with the field
// withheld of x-chalkos-kind.
func withheldSchema(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var sch struct {
		Kind struct {
			Withheld bool `json:"withheld"`
		} `json:"x-chalkos-kind"`
	}
	if err := json.Unmarshal(data, &sch); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return sch.Kind.Withheld, nil
}
