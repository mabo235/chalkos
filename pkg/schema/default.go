package schema

import (
	"fmt"
	"maps"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Fill checks doc against the schema of its kind and returns it with the defaults of that schema.
func (s *Schemas) Fill(doc map[string]any) (map[string]any, error) {
	if err := s.Validate(doc); err != nil {
		return nil, err
	}
	return s.Default(doc)
}

// Default returns doc with the defaults of its kind's schema for all missing fields. This applies
// at every level: in objects of doc, in list items and in map values. doc must be valid. Defaults
// are copied, so documents do not share them.
func (s *Schemas) Default(doc map[string]any) (map[string]any, error) {
	apiVersion, _ := doc["apiVersion"].(string)
	kind, _ := doc["kind"].(string)
	sch, ok := s.schemas[key(apiVersion, kind)]
	if !ok {
		return nil, fmt.Errorf("does not accept kind %q of apiVersion %q", kind, apiVersion)
	}
	// fill returns the same type it gets, which is an object here.
	return fill(sch, doc).(map[string]any), nil
}

func fill(sch *jsonschema.Schema, v any) any {
	// A schema with $ref carries no other keyword of its own: the generators never emit both.
	sch = Resolve(sch)
	switch v := v.(type) {
	case map[string]any:
		if len(sch.AnyOf) > 0 {
			return fill(branchFor(sch.AnyOf, v), v)
		}
		out := maps.Clone(v)
		for name, prop := range sch.Properties {
			if val, ok := out[name]; ok {
				out[name] = fill(prop, val)
			} else if d := defaultOf(prop); d != nil {
				out[name] = fill(prop, DeepCopy(*d))
			} else if isGroup(prop) {
				// A group of options, such as encryption, has no default of its own. As in the
				// module system, it exists whenever its options have defaults.
				if group := fill(prop, map[string]any{}).(map[string]any); len(group) > 0 {
					out[name] = group
				}
			}
		}
		if extra, ok := sch.AdditionalProperties.(*jsonschema.Schema); ok {
			for name, val := range out {
				if _, declared := sch.Properties[name]; !declared {
					out[name] = fill(extra, val)
				}
			}
		}
		return out
	case []any:
		if len(sch.AnyOf) > 0 {
			return fill(branchFor(sch.AnyOf, v), v)
		}
		if sch.Items2020 == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = fill(sch.Items2020, item)
		}
		return out
	default:
		return v
	}
}

// isGroup reports whether a schema is a plain object with declared properties, which is how a group
// of options is converted. A map or a nullable value is not a group.
func isGroup(sch *jsonschema.Schema) bool {
	sch = Resolve(sch)
	return len(sch.AnyOf) == 0 && len(sch.Properties) > 0
}

// defaultOf returns the default of a property. If the property has none itself, it follows $ref.
func defaultOf(sch *jsonschema.Schema) *any {
	for sch.Default == nil && sch.Ref != nil {
		sch = sch.Ref
	}
	return sch.Default
}

// DeepCopy copies a decoded JSON value, including nested objects and arrays.
func DeepCopy(v any) any { return MapJSON(v, func(x any) any { return x }) }

// MapJSON copies a decoded JSON value and applies leaf to each value that is neither an object nor
// an array.
func MapJSON(v any, leaf func(any) any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = MapJSON(e, leaf)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = MapJSON(e, leaf)
		}
		return out
	}
	return leaf(v)
}
