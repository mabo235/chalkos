package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/imageref"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// normalisers has a function for each of schema.Normalisers. It converts a string into the form
// used for comparison, and returns false for a string it cannot read. ip and cidr compare like ip()
// and cidr() in rules, and host like RegistriesOf compares registry hosts.
var normalisers = map[string]func(string) (string, bool){
	"ip": func(s string) (string, bool) {
		a, err := netip.ParseAddr(s)
		return a.String(), err == nil
	},
	"cidr": func(s string) (string, bool) {
		p, err := netip.ParsePrefix(s)
		return p.Masked().String(), err == nil
	},
	"host": func(s string) (string, bool) {
		h, err := imageref.RegistryHost(s)
		return h, err == nil
	},
	"lower": func(s string) (string, bool) { return strings.ToLower(s), true },
}

// keyOf returns the form of v used for comparison, tagged so that values of different types never
// have the same encoding. Strings are normalised with as. Numbers are compared as exact rationals,
// so 100 equals 1e2. ok is false if the normaliser cannot read the value.
func keyOf(v any, as string) (key [2]any, ok bool) {
	if v == nil {
		return [2]any{"value", nil}, true
	}
	if as != "" {
		s, isString := v.(string)
		if !isString {
			return key, false
		}
		n, ok := normalisers[as](s)
		return [2]any{"value", n}, ok
	}
	if n, isNumber := v.(json.Number); isNumber {
		if r, ok := new(big.Rat).SetString(string(n)); ok {
			return [2]any{"number", r.RatString()}, true
		}
	}
	return [2]any{"value", v}, true
}

// occurrence is one place where a document contains a key: the paths of the key's members and their
// values as written in the document.
type occurrence struct {
	doc    ID
	paths  []string
	values []any
}

// label returns the occurrence's path, or a tuple of its members' paths.
func (o occurrence) label() string {
	if len(o.paths) == 1 {
		return o.paths[0]
	}
	return "(" + strings.Join(o.paths, ", ") + ")"
}

// shown returns the occurrence's value for a message, or a tuple of its members' values. Strings
// are quoted and anything else is JSON.
func (o occurrence) shown() string {
	var vs []string
	for _, v := range o.values {
		switch v := v.(type) {
		case string:
			vs = append(vs, strconv.Quote(v))
		case json.Number:
			vs = append(vs, string(v))
		default:
			data, _ := json.Marshal(v)
			vs = append(vs, string(data))
		}
	}
	if len(vs) == 1 {
		return vs[0]
	}
	return "(" + strings.Join(vs, ", ") + ")"
}

// occurrences returns the keys in n that decl covers: one for its value, or one per list item. A
// key is skipped if all its members are null, or if any of them is unreadable; the field's type or
// a rule refuses unreadable values. In a tuple, null members compare as equal.
func occurrences(doc ID, n schema.Node, decl schema.Unique) (keys []string, occs []occurrence) {
	type at struct {
		v    any
		path string
	}
	var values []at
	if items, ok := n.Value.([]any); ok {
		for i, item := range items {
			values = append(values, at{item, n.Path + "[" + strconv.Itoa(i) + "]"})
		}
	} else {
		values = append(values, at{n.Value, n.Path})
	}
	for _, x := range values {
		o := occurrence{doc: doc}
		var key [][2]any
		usable, given := true, false
		if len(decl.By) == 0 {
			k, ok := keyOf(x.v, decl.As)
			o.paths, o.values, key = []string{x.path}, []any{x.v}, [][2]any{k}
			usable, given = ok, x.v != nil
		} else {
			obj, _ := x.v.(map[string]any)
			for _, f := range decl.By {
				v := obj[f.Field]
				k, ok := keyOf(v, f.As)
				usable, given = usable && ok, given || v != nil
				o.paths = append(o.paths, schema.PropertyPath(x.path, f.Field))
				o.values, key = append(o.values, v), append(key, k)
			}
		}
		if !usable || !given {
			continue
		}
		// This cannot fail: the values were decoded by Parse or FromJSON.
		data, err := json.Marshal(key)
		if err != nil {
			panic(fmt.Sprintf("%s: %s: encoding a unique key: %v", doc, x.path, err))
		}
		keys, occs = append(keys, string(data)), append(occs, o)
	}
	return keys, occs
}

// checkUnique refuses docs if a value covered by a uniqueness declaration in their schemas occurs
// more than once, either within one list or in all documents of the kind. It reports all repeats
// together, sorted.
func checkUnique(docs Documents, s *schema.Schemas) error {
	type group struct {
		decl schema.Unique
		occs []occurrence
	}
	// A group collects the occurrences of one key under the i-th declaration of a schema node. The
	// declaration covers every document of the kind. With "list", it only covers a single list,
	// which name and path identify.
	type groupID struct {
		apiVersion, kind, field string
		i                       int
		name, path, key         string
	}
	groups := map[groupID]*group{}
	var lines []string
	for _, d := range docs {
		walk(d, s, func(n schema.Node) bool {
			for i, decl := range n.Annotations().Unique {
				scope := groupID{apiVersion: d.APIVersion, kind: d.Kind, field: schema.FieldPath(n.Field), i: i}
				if decl.Across == "list" {
					scope.name, scope.path = d.Name, n.Path
				}
				keys, occs := occurrences(d.ID(), n, decl)
				for j, k := range keys {
					id := scope
					id.key = k
					g := groups[id]
					if g == nil {
						g = &group{decl: decl}
						groups[id] = g
					}
					g.occs = append(g.occs, occs[j])
				}
			}
			return true
		})
	}
	for _, g := range groups {
		if len(g.occs) > 1 {
			lines = append(lines, uniqueLine(g.occs, g.decl.Hint))
		}
	}
	if len(lines) == 0 {
		return nil
	}
	slices.Sort(lines)
	return errors.New(strings.Join(lines, "\n"))
}

// uniqueLine returns the refusal for a repeated key. If all occurrences have the same path, each in
// its own document, it lists the documents and then the path. Otherwise it lists each document with
// its paths. The value follows after a colon.
func uniqueLine(occs []occurrence, hint string) string {
	sameLabel := true
	for _, o := range occs[1:] {
		sameLabel = sameLabel && o.label() == occs[0].label()
	}
	var parts []string
	for i, o := range occs {
		switch {
		case sameLabel:
			parts = append(parts, o.doc.String())
		case i == 0 || o.doc != occs[i-1].doc:
			parts = append(parts, o.doc.String()+": "+o.label())
		default:
			parts = append(parts, o.label())
		}
	}
	where := strings.Join(parts, ", ") + ":"
	if sameLabel {
		where += " " + occs[0].label()
	}
	line := where + " " + occs[0].shown() + " is not unique"
	if hint != "" {
		line += "; " + hint
	}
	return line
}
