package rules

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// SchemaTypes derives CEL types from JSON Schemas. Rules use them for a kind's documents, and
// descriptors for a hook's facts.
//
//   - An object that allows only its declared properties is an object type. Reading an undeclared
//     field then fails the check.
//   - An object whose other fields share a schema is a map.
//   - A list is a list of its items' type. Strings, bools and integers have their own types.
//   - An anyOf of null and an object type, as nullOr writes a submodule, is that object type.
//   - Everything else is dyn. This includes any other anyOf, and objects that allow any field,
//     such as an embedded Kubernetes object. It also includes numbers, because celValue turns a
//     whole number into an int.
//
// The types are only for the check. The values stay JSON maps and lists, from which CEL selects by
// key.
type SchemaTypes struct {
	types.Provider
	prefix string
	// named maps a schema, with $ref followed, to its object type.
	named map[*jsonschema.Schema]*types.Type
	// fields maps the name of each object type to its fields.
	fields map[string]map[string]*types.Type
}

// NewSchemaTypes returns types whose object type names start with prefix. For rules this is the
// name of the kind. They include chalkos.Node, the type of the variable node.
func NewSchemaTypes(prefix string) (*SchemaTypes, error) {
	provider, err := newNodeProvider()
	if err != nil {
		return nil, err
	}
	return &SchemaTypes{Provider: provider, prefix: prefix, named: map[*jsonschema.Schema]*types.Type{}, fields: map[string]map[string]*types.Type{}}, nil
}

// Of returns the type of a value with the schema s at field. The name of an object type, which
// appears in error messages, is the prefix and the field where the type is first found.
func (k *SchemaTypes) Of(s *jsonschema.Schema, field []string) *types.Type {
	s = schema.Resolve(s)
	if t, ok := k.named[s]; ok {
		return t
	}
	if len(s.AnyOf) > 0 {
		return k.anyOf(s.AnyOf, field)
	}
	var names []string
	if s.Types != nil {
		names = s.Types.ToStrings()
	} else if s.Enum != nil && !slices.ContainsFunc(s.Enum.Values, func(v any) bool { _, ok := v.(string); return !ok }) {
		names = []string{"string"}
	}
	if len(names) != 1 {
		return types.DynType
	}
	switch names[0] {
	case "string":
		return types.StringType
	case "boolean":
		return types.BoolType
	case "integer":
		return types.IntType
	case "array":
		if s.Items2020 == nil {
			return types.NewListType(types.DynType)
		}
		return types.NewListType(k.Of(s.Items2020, append(slices.Clip(field), schema.ItemStep)))
	case "object":
		switch extra := s.AdditionalProperties.(type) {
		case *jsonschema.Schema:
			if len(s.Properties) == 0 {
				return types.NewMapType(types.StringType, k.Of(extra, append(slices.Clip(field), schema.ValueStep)))
			}
		case bool:
			if !extra {
				return k.object(s, field)
			}
		}
	}
	return types.DynType
}

// anyOf returns the type of a value that matches one of the branches. CEL's object types may be
// null, so null and one object type give that object type. Anything else gives dyn.
func (k *SchemaTypes) anyOf(branches []*jsonschema.Schema, field []string) *types.Type {
	var t *types.Type
	for _, b := range branches {
		r := schema.Resolve(b)
		if r.Types != nil && slices.Equal(r.Types.ToStrings(), []string{"null"}) {
			continue
		}
		if t != nil {
			return types.DynType
		}
		t = k.Of(r, field)
	}
	if t == nil || t.Kind() != types.StructKind {
		return types.DynType
	}
	return t
}

// object returns the object type of s. Its fields get the types of their schemas.
func (k *SchemaTypes) object(s *jsonschema.Schema, field []string) *types.Type {
	name := k.prefix
	if len(field) > 0 {
		name += "." + schema.FieldPath(field)
	}
	t := types.NewObjectType(name)
	k.named[s] = t
	fields := map[string]*types.Type{}
	k.fields[name] = fields
	for _, prop := range slices.Sorted(maps.Keys(s.Properties)) {
		fields[prop] = k.Of(s.Properties[prop], append(slices.Clip(field), prop))
	}
	return t
}

// indexes lets rules index an object type by a string. Rules need this for fields whose name CEL
// reserves, as in o["in"], and for names from a value, as in o[family]. The result is dyn.
// fieldsRead checks literal names.
//
// The overload on chalkos_none, a type no value has, makes a dyn indexed by a string give dyn too.
// With only the map's overload, the type of the result would stay open. In `n in m ? m[n] : null`
// the check would then take it for null.
func (k *SchemaTypes) indexes() cel.EnvOption {
	overloads := []cel.FunctionOpt{cel.Overload("chalkos_index_none", []*cel.Type{cel.OpaqueType("chalkos_none"), cel.StringType}, cel.DynType)}
	for _, name := range slices.Sorted(maps.Keys(k.fields)) {
		overloads = append(overloads, cel.Overload("chalkos_index_"+name, []*cel.Type{types.NewObjectType(name), cel.StringType}, cel.DynType))
	}
	return cel.Function(operators.Index, overloads...)
}

// fieldsRead returns the fields of object types that a checked expression reads, sorted. It counts
// selects and indexes by a string literal. An error may show these names, because they come from
// the schema.
//
// It returns none if the expression looks up a key by a value, because a missing key of that lookup
// cannot be distinguished from a missing field. A lookup in documents or oldDocuments with the
// variable of a loop over them does not count.
//
// An index by a string literal that the object type does not declare is an error, as it is for a
// select.
func (k *SchemaTypes) fieldsRead(checked *cel.Ast) ([]string, error) {
	a := checked.NativeRep()
	var read, errs []string
	byValue := false
	// names maps documents and oldDocuments to the variables of the loops over them.
	names := map[string][]string{}
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() != celast.ComprehensionKind {
			return
		}
		c := e.AsComprehension()
		if r := c.IterRange(); r.Kind() == celast.IdentKind {
			names[r.AsIdent()] = append(names[r.AsIdent()], c.IterVar())
		}
	}))
	isName := func(m, key celast.Expr) bool {
		return m.Kind() == celast.IdentKind && (m.AsIdent() == "documents" || m.AsIdent() == "oldDocuments") &&
			key.Kind() == celast.IdentKind && slices.Contains(names[m.AsIdent()], key.AsIdent())
	}
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		var operand celast.Expr
		var field string
		switch {
		case e.Kind() == celast.SelectKind && !e.AsSelect().IsTestOnly():
			operand, field = e.AsSelect().Operand(), e.AsSelect().FieldName()
		case e.Kind() == celast.CallKind && e.AsCall().FunctionName() == operators.Index:
			args := e.AsCall().Args()
			var isLiteral bool
			if field, isLiteral = stringLiteral(args[1]); !isLiteral {
				if a.GetType(args[0].ID()).Kind() != types.ListKind && !isName(args[0], args[1]) {
					byValue = true
				}
				return
			}
			operand = args[0]
		default:
			return
		}
		fields, ok := k.fields[a.GetType(operand.ID()).TypeName()]
		if !ok {
			return
		}
		if _, declared := fields[field]; !declared {
			loc := a.SourceInfo().GetStartLocation(e.ID())
			errs = append(errs, fmt.Sprintf("ERROR: <input>:%d:%d: undefined field '%s'", loc.Line(), loc.Column()+1, field))
		} else if !slices.Contains(read, field) {
			read = append(read, field)
		}
	}))
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "\n"))
	}
	if byValue {
		return nil, nil
	}
	slices.Sort(read)
	return read, nil
}

func (k *SchemaTypes) FindStructType(name string) (*types.Type, bool) {
	if _, ok := k.fields[name]; ok {
		return types.NewTypeTypeWithParam(types.NewObjectType(name)), true
	}
	return k.Provider.FindStructType(name)
}

func (k *SchemaTypes) FindStructFieldNames(name string) ([]string, bool) {
	if fields, ok := k.fields[name]; ok {
		names := make([]string, 0, len(fields))
		for f := range fields {
			names = append(names, f)
		}
		slices.Sort(names)
		return names, true
	}
	return k.Provider.FindStructFieldNames(name)
}

// FindStructFieldType returns only the type of a declared field and no function to read it.
// Evaluation therefore selects the field from the JSON map by key.
func (k *SchemaTypes) FindStructFieldType(name, field string) (*types.FieldType, bool) {
	if fields, ok := k.fields[name]; ok {
		t, ok := fields[field]
		if !ok {
			return nil, false
		}
		return &types.FieldType{Type: t}, true
	}
	return k.Provider.FindStructFieldType(name, field)
}
