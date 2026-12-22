package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// Document is one config document.
type Document struct {
	APIVersion string
	Kind       string
	Name       string
	// Object is the whole document without any reinterpreted scalars. Strings, timestamps and
	// binary values keep their text. Numbers are exact json.Numbers, and integers are in plain
	// digits.
	Object map[string]any
}

// Documents are a node's config documents.
type Documents []Document

// Of returns the documents of a kind, in their original order.
func (docs Documents) Of(apiVersion, kind string) Documents {
	var out Documents
	for _, d := range docs {
		if d.APIVersion == apiVersion && d.Kind == kind {
			out = append(out, d)
		}
	}
	return out
}

// Single returns the document of a kind if docs contains exactly one.
func (docs Documents) Single(apiVersion, kind string) (Document, bool) {
	if found := docs.Of(apiVersion, kind); len(found) == 1 {
		return found[0], true
	}
	return Document{}, false
}

// jsonNumber matches a JSON number literal.
var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// mergeTag is the short form of the YAML tag of a plain "<<" scalar.
const mergeTag = "!!merge"

// Parse reads the documents of a YAML stream and skips empty ones. Every scalar keeps its exact
// value: a date does not become a time.Time, and no number loses precision. Mapping keys must be
// unique strings.
//
// Aliases and merge keys (<<) are refused, and the error names the document and line. The stream
// may come from any peer over RPC, and an alias may refer to itself or expand exponentially.
func Parse(r io.Reader) ([]Document, error) {
	loader, err := yaml.NewLoader(r)
	if err != nil {
		return nil, err
	}
	var docs []Document
	for i := 1; ; i++ {
		var doc yaml.Node
		err := loader.Load(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", i, err)
		}
		root := &doc
		if doc.Kind == yaml.DocumentNode {
			if len(doc.Content) == 0 {
				continue
			}
			root = doc.Content[0]
		}
		v, err := nodeValue(i, root)
		if err != nil {
			return nil, err
		}
		if v == nil {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("document %d is not an object", i)
		}
		docs = append(docs, FromObject(m))
	}
}

// nodeValue converts a parsed YAML node into the types used in config documents: map[string]any,
// []any, string, bool, json.Number and nil.
func nodeValue(doc int, n *yaml.Node) (any, error) {
	switch n.Kind {
	case yaml.ScalarNode:
		return scalarValue(doc, n)
	case yaml.MappingNode:
		return mappingValue(doc, n)
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := nodeValue(doc, item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.AliasNode:
		return nil, aliasError(doc, n)
	default:
		return nil, fmt.Errorf("document %d, line %d: cannot read this node", doc, n.Line)
	}
}

// scalarValue returns a scalar node's value according to its YAML tag. !!int and !!float become an
// exact json.Number in JSON's spelling. !!str, !!timestamp and !!binary keep the node's text, so
// that they do not turn into a time.Time or decoded bytes. The other results are nil and bool.
func scalarValue(doc int, n *yaml.Node) (any, error) {
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!bool":
		var b bool
		if err := n.Load(&b); err != nil {
			return nil, fmt.Errorf("document %d, line %d: %w", doc, n.Line, err)
		}
		return b, nil
	case "!!int":
		// YAML also allows integers in hex, octal and binary, and with _ separators. JSON allows
		// none of these, so write the integer in decimal. It can have any size.
		var i big.Int
		if _, ok := i.SetString(strings.ReplaceAll(n.Value, "_", ""), 0); !ok {
			return nil, fmt.Errorf("document %d, line %d: %s is not an integer", doc, n.Line, n.Value)
		}
		return json.Number(i.String()), nil
	case "!!float":
		var f float64
		if err := n.Load(&f); err != nil {
			return nil, fmt.Errorf("document %d, line %d: %w", doc, n.Line, err)
		}
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("document %d, line %d: %s is not a finite number", doc, n.Line, n.Value)
		}
		// Keep a valid JSON number literal as written, so that none of its digits are rounded away.
		// Any other YAML spelling, such as +1.5 or .5, becomes the shortest JSON form of the same
		// float.
		if jsonNumber.MatchString(n.Value) {
			return json.Number(n.Value), nil
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	case "!!str", "!!timestamp", "!!binary":
		return n.Value, nil
	case mergeTag:
		return nil, fmt.Errorf("document %d, line %d: merge keys (<<) are not supported", doc, n.Line)
	default:
		return nil, fmt.Errorf("document %d, line %d: cannot read a value tagged %s", doc, n.Line, n.ShortTag())
	}
}

// aliasError refuses an alias; config never needs one.
func aliasError(doc int, n *yaml.Node) error {
	return fmt.Errorf("document %d, line %d: aliases (*%s) are not supported", doc, n.Line, n.Value)
}

// mappingValue converts a mapping node. Every key must be a unique string. This way no number or
// date silently becomes a field name, and no value silently replaces another.
func mappingValue(doc int, n *yaml.Node) (map[string]any, error) {
	out := make(map[string]any, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := n.Content[i]
		if key.Kind == yaml.AliasNode {
			return nil, aliasError(doc, key)
		}
		if key.Kind == yaml.ScalarNode && key.ShortTag() == mergeTag {
			return nil, fmt.Errorf("document %d, line %d: merge keys (<<) are not supported", doc, key.Line)
		}
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
			return nil, fmt.Errorf("document %d, line %d: key %s is not a string; quote it", doc, key.Line, keyText(key))
		}
		if _, dup := out[key.Value]; dup {
			return nil, fmt.Errorf("document %d, line %d: key %s appears twice", doc, key.Line, key.Value)
		}
		val, err := nodeValue(doc, n.Content[i+1])
		if err != nil {
			return nil, err
		}
		out[key.Value] = val
	}
	return out, nil
}

// keyText returns a mapping key for an error message: the text of a scalar, or the tag of a mapping
// or sequence, which has no single value to show.
func keyText(n *yaml.Node) string {
	if n.Kind == yaml.ScalarNode {
		return n.Value
	}
	return n.ShortTag()
}

// DecodeSpec decodes the document's spec into v. Numbers in untyped fields, such as a field with
// free-form JSON, stay exact json.Numbers.
func (d Document) DecodeSpec(v any) error {
	b, err := json.Marshal(d.Object["spec"])
	if err != nil {
		return err
	}
	if err := jsonfile.DecodeExact(b, v); err != nil {
		return fmt.Errorf("%s %q: %w", d.Kind, d.Name, err)
	}
	return nil
}

func (d Document) String() string { return fmt.Sprintf("%s %q", d.Kind, d.Name) }

// FromObject returns the document for an object decoded from YAML or JSON. Integral rewrites whole
// numbers in plain digits. Every document passes through here, so every reader sees 100 where the
// config says 100.0.
func FromObject(m map[string]any) Document {
	m, _ = Integral(m).(map[string]any)
	d := Document{Object: m}
	d.APIVersion, _ = m["apiVersion"].(string)
	d.Kind, _ = m["kind"].(string)
	if md, ok := m["metadata"].(map[string]any); ok {
		d.Name, _ = md["name"].(string)
	}
	return d
}

// IsSecret reports whether d is a Secret. Its values only reach the units whose kinds reference
// them.
func (d Document) IsSecret() bool { return d.APIVersion == CoreAPI && d.Kind == "Secret" }

// SortDocuments orders docs by apiVersion, kind and name.
func SortDocuments(docs []Document) {
	slices.SortStableFunc(docs, func(a, b Document) int {
		return cmp.Or(cmp.Compare(a.APIVersion, b.APIVersion), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
}
