package schema

import (
	"maps"
	"regexp"
	"slices"
	"strconv"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The steps of a Field that are not property names.
const (
	// ItemStep stands for each item of a list.
	ItemStep = "[]"
	// ValueStep stands for each value of a map.
	ValueStep = "<name>"
)

// A Node is a schema node that a walk reaches: a property, the items of a list, the values of a map
// or a branch of an anyOf. For a node with $ref, the walk follows the chain to its end. The
// keywords beside each $ref override those of the target. compile refuses x-chalkos-* keywords
// there. The walks do not follow other applicators such as allOf or oneOf, because the kinds'
// schemas do not use them.
type Node struct {
	// Schema is the node, with $ref followed.
	Schema *jsonschema.Schema
	// Field is the node's position in the schema, with one step per level below the document. A
	// step is a property's name, ItemStep or ValueStep. Field is empty at the root. A branch of an
	// anyOf has the Field of the anyOf.
	Field []string
	// Path is the path below the document. In Walk it is that of the value, such as
	// spec.rules[2].to. In WalkSchema it is that of the field, in the form of FieldPath.
	Path string
	// Value is the value the node describes, in Walk only. It is nil if the document leaves it out.
	Value any

	// written is the node as written in the schema, before $ref is followed.
	written *jsonschema.Schema
}

// Annotations returns the node's annotations (see AnnotationsOf).
func (n Node) Annotations() Annotations { return AnnotationsOf(n.Schema) }

// Keywords returns the node's keywords (see KeywordsOf).
func (n Node) Keywords() map[string]any { return KeywordsOf(n.written) }

// FieldPath writes a Field as a path, such as spec.rules[].to or spec.nodes.<name>.address. A
// property follows a dot, or is in quoted brackets if its name is not a plain identifier. [] stands
// for each item of a list and .<name> for each value of a map.
func FieldPath(field []string) string {
	path := ""
	for _, step := range field {
		switch step {
		case ItemStep:
			path += ItemStep
		case ValueStep:
			path += "." + ValueStep
		default:
			path = PropertyPath(path, step)
		}
	}
	return path
}

// plainKey matches the field names and map keys that a path writes after a dot. Any other name is
// written in quoted brackets.
var plainKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// PropertyPath returns path with name appended, the name of a field or a map key.
func PropertyPath(path, name string) string {
	switch {
	case !plainKey.MatchString(name):
		return path + "[" + strconv.Quote(name) + "]"
	case path == "":
		return name
	}
	return path + "." + name
}

// Resolve follows a chain of $ref from s and returns the schema at its end.
func Resolve(s *jsonschema.Schema) *jsonschema.Schema {
	for s.Ref != nil {
		s = s.Ref
	}
	return s
}

// Walk visits v, which is a document of the kind or a value in one, together with the kind's
// schema. It visits fields in name order. visit returns whether to descend. For an anyOf it follows
// the branch that branchFor returns. It skips keys and items that the schema does not describe, and
// visits nothing if the schemas do not declare the kind.
func (s *Schemas) Walk(apiVersion, kind string, v any, visit func(Node) bool) {
	if sch, ok := s.schemas[key(apiVersion, kind)]; ok {
		walkValue(Node{Schema: sch, Value: v}, visit)
	}
}

func walkValue(n Node, visit func(Node) bool) {
	n.written, n.Schema = n.Schema, Resolve(n.Schema)
	if !visit(n) {
		return
	}
	if len(n.Schema.AnyOf) > 0 {
		walkValue(Node{Schema: branchFor(n.Schema.AnyOf, n.Value), Field: n.Field, Path: n.Path, Value: n.Value}, visit)
		return
	}
	switch val := n.Value.(type) {
	case map[string]any:
		extra, _ := n.Schema.AdditionalProperties.(*jsonschema.Schema)
		for _, name := range slices.Sorted(maps.Keys(val)) {
			prop, step := n.Schema.Properties[name], name
			if prop == nil {
				prop, step = extra, ValueStep
			}
			if prop == nil {
				continue
			}
			walkValue(Node{Schema: prop, Field: append(slices.Clip(n.Field), step), Path: PropertyPath(n.Path, name), Value: val[name]}, visit)
		}
	case []any:
		if n.Schema.Items2020 == nil {
			return
		}
		for i, item := range val {
			walkValue(Node{Schema: n.Schema.Items2020, Field: append(slices.Clip(n.Field), ItemStep), Path: n.Path + "[" + strconv.Itoa(i) + "]", Value: item}, visit)
		}
	}
}

// WalkSchema visits the kind's schema without a value, with fields in name order. visit returns
// whether to descend. Without a value it cannot select a branch of an anyOf, so it visits all of
// them. It skips a schema that is already above it on its path, so that a recursive schema ends. It
// visits nothing if the schemas do not declare the kind.
func (s *Schemas) WalkSchema(apiVersion, kind string, visit func(Node) bool) {
	if sch, ok := s.schemas[key(apiVersion, kind)]; ok {
		walkSchema(Node{Schema: sch}, nil, visit)
	}
}

func walkSchema(n Node, on []*jsonschema.Schema, visit func(Node) bool) {
	n.written, n.Schema = n.Schema, Resolve(n.Schema)
	if slices.Contains(on, n.Schema) {
		return
	}
	n.Path = FieldPath(n.Field)
	if !visit(n) {
		return
	}
	on = append(on, n.Schema)
	below := func(sch *jsonschema.Schema, step string) {
		walkSchema(Node{Schema: sch, Field: append(slices.Clip(n.Field), step)}, slices.Clip(on), visit)
	}
	for _, name := range slices.Sorted(maps.Keys(n.Schema.Properties)) {
		below(n.Schema.Properties[name], name)
	}
	if extra, ok := n.Schema.AdditionalProperties.(*jsonschema.Schema); ok {
		below(extra, ValueStep)
	}
	if n.Schema.Items2020 != nil {
		below(n.Schema.Items2020, ItemStep)
	}
	for _, b := range n.Schema.AnyOf {
		walkSchema(Node{Schema: b, Field: n.Field}, slices.Clip(on), visit)
	}
}

// branchFor returns the first anyOf branch whose type matches the JSON type of v, after following
// $ref. An example is the object branch of a nullable object, or of a networkd section that may be
// an object or a list. If no branch matches, it returns the first one.
func branchFor(branches []*jsonschema.Schema, v any) *jsonschema.Schema {
	for _, b := range branches {
		r := b
		for r.Ref != nil && r.Types == nil {
			r = r.Ref
		}
		if r.Types == nil {
			continue
		}
		types := r.Types.ToStrings()
		for _, t := range jsonTypes(v) {
			if slices.Contains(types, t) {
				return b
			}
		}
	}
	return branches[0]
}

// jsonTypes returns the JSON Schema types that match v, a decoded JSON value.
func jsonTypes(v any) []string {
	switch v.(type) {
	case nil:
		return []string{"null"}
	case []any:
		return []string{"array"}
	case map[string]any:
		return []string{"object"}
	case string:
		return []string{"string"}
	case bool:
		return []string{"boolean"}
	}
	return []string{"number", "integer"}
}
