// Package kinddiff compares two images' single-version config contracts.
package kinddiff

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Change describes a potential migration without disclosing values or rule text.
type Change struct {
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	Severity string `json:"severity"`
	Change   string `json:"change"`
	Guidance string `json:"guidance"`
}

const (
	// Breaking marks changes that require migration.
	Breaking = "breaking"
	// Unverified marks restrictions whose compatibility cannot be established.
	Unverified = "unverified"
	review     = "review"
	migrate    = "Migrate affected documents explicitly and keep the original for fallback."
	inspect    = "Review affected documents and test the transition on both images."
)

// Compare matches kinds by group and name. Each image must supply a single version per kind.
func Compare(previous, candidate *schema.Schemas) ([]Change, error) {
	before, err := index(previous)
	if err != nil {
		return nil, fmt.Errorf("previous: %w", err)
	}
	after, err := index(candidate)
	if err != nil {
		return nil, fmt.Errorf("candidate: %w", err)
	}
	changes := []Change{}
	for _, id := range keys(before, after) {
		a, had := before[id]
		b, has := after[id]
		emit := func(path, severity, what, guide string) {
			if path == "" {
				path = "$"
			}
			changes = append(changes, Change{id, path, severity, what, guide})
		}
		switch {
		case !has:
			emit("", Breaking, "kind removed", migrate)
		case !had:
			emit("", review, "kind added", "Check for a rename and update references.")
		default:
			if a.APIVersion != b.APIVersion {
				emit("", Breaking, a.APIVersion+" -> "+b.APIVersion, migrate)
			}
			if a.Withheld != b.Withheld {
				emit("", review, "withheld changed", "Check credential access and exposure in world-readable config.")
			}
			if !a.Multiple && b.Multiple {
				emit("", review, "multiple documents allowed", inspect)
			}
			if a.Multiple && !b.Multiple {
				emit("", Breaking, "multiple documents no longer allowed", migrate)
			}
			old, newFields := fields(previous, a), fields(candidate, b)
			for _, path := range keys(old, newFields) {
				compareField(path, lookup(old, path), lookup(newFields, path), emit)
			}
		}
	}
	return changes, nil
}

func index(s *schema.Schemas) (map[string]schema.Kind, error) {
	out := map[string]schema.Kind{}
	for _, k := range s.Kinds() {
		id := k.Group() + "/" + k.Kind
		if _, ok := out[id]; ok {
			return nil, fmt.Errorf("multiple versions of %s", id)
		}
		out[id] = k
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty schema set")
	}
	return out, nil
}

func keys[T any](a, b map[string]T) []string {
	names := make(map[string]T, len(a)+len(b))
	maps.Copy(names, a)
	maps.Copy(names, b)
	return slices.Sorted(maps.Keys(names))
}

// A collection without items or additionalProperties accepts every
// value. Compare a newly constrained child against that implicit schema.
func lookup(fields map[string][]map[string]any, path string) []map[string]any {
	if nodes := fields[path]; len(nodes) > 0 {
		return nodes
	}
	for _, step := range []string{schema.ItemStep, schema.ValueStep} {
		suffix := step
		if step == schema.ValueStep {
			suffix = "." + step
		}
		if parent, ok := strings.CutSuffix(path, suffix); ok {
			ancestors := lookup(fields, parent)
			if len(ancestors) == 0 {
				return nil
			}
			if summarize(ancestors).single && !admitsChild(ancestors[0], step) {
				return []map[string]any{{"forbidden": true}}
			}
			return []map[string]any{{"accepts null": true}}
		}
	}
	return nil
}

func admitsChild(parent map[string]any, step string) bool {
	if parent["forbidden"] == true {
		return false
	}
	switch step {
	case schema.ItemStep:
		return types(parent["type"])["array"]
	case schema.ValueStep:
		return types(parent["type"])["object"]
	}
	return true
}

// Keep all branches at a shared anyOf path. Compare child schemas at their own paths.
func fields(s *schema.Schemas, k schema.Kind) map[string][]map[string]any {
	result := map[string][]map[string]any{}
	s.WalkSchema(k.APIVersion, k.Kind, func(n schema.Node) bool {
		// The walk visits a branch immediately before its children. Ignore
		// collection keywords that cannot apply to this parent's type.
		if depth := len(n.Field); depth > 0 {
			parent := result[schema.FieldPath(n.Field[:depth-1])]
			if !admitsChild(parent[len(parent)-1], n.Field[depth-1]) {
				return false
			}
		}
		kw := map[string]any{}
		maps.Copy(kw, n.Keywords())
		for _, key := range []string{"properties", "$defs", "definitions", "$id", "$schema", "title", "description", "examples", "$comment", "x-chalkos-kind"} {
			delete(kw, key)
		}
		// WalkSchema visits boolean properties and items, but a boolean
		// additionalProperties lives on the parent in the compiled schema.
		if n.Schema.Bool != nil && !*n.Schema.Bool {
			kw["forbidden"] = true
		}
		if kw["additionalProperties"] == false && admitsChild(kw, schema.ValueStep) {
			child := n.Path + ".<name>"
			result[child] = append(result[child], map[string]any{"forbidden": true})
		}
		delete(kw, "additionalProperties")
		delete(kw, "items")
		if branches := len(n.Schema.AnyOf); branches > 0 {
			kw["anyOf"] = branches
		}
		if names, ok := kw["type"].([]any); ok && len(names) == 1 {
			kw["type"] = names[0]
		}
		kw["accepts null"] = n.Schema.Validate(nil) == nil
		if rules := n.Annotations().KindRules; len(rules) > 0 {
			kw["kind rules"] = rules
		}
		result[n.Path] = append(result[n.Path], kw)
		return true
	})
	for _, nodes := range result {
		normalizeUnion(nodes)
	}
	return result
}

func compareField(path string, old, next []map[string]any, emit func(string, string, string, string)) {
	if len(next) == 0 {
		emit(path, Breaking, "field removed", migrate)
		return
	}
	before, after := summarize(old), summarize(next)
	sameField := before.single && after.single
	multiple := len(old) > 1 || len(next) > 1
	lostNull := multiple && before.nullable && !after.nullable
	if len(old) == 0 {
		emit(path, review, "field added", inspect)
	} else if len(old) == 1 && old[0]["forbidden"] == true {
		if next[0]["forbidden"] != true {
			emit(path, review, "field allowed", inspect)
		}
		return
	} else if lostNull {
		emit(path, Breaking, "null no longer accepted", migrate)
	}
	for i, b := range next {
		a := map[string]any{}
		if i < len(old) {
			a = old[i]
		}
		if a["forbidden"] == true && b["forbidden"] != true {
			emit(path, review, "field allowed", inspect)
			continue
		}
		for _, key := range keys(a, b) {
			x, had := a[key]
			y, has := b[key]
			if had == has && equalJSON(x, y) {
				continue
			}
			switch key {
			case "accepts null":
				continue
			case "pattern", "format":
				if len(old) > 0 && has && (!sameField || types(old[0]["type"])["string"]) {
					emit(path, Unverified, key+" changed", "Check previously accepted strings against the new "+key+" before migrating.")
				} else if had {
					emit(path, review, key+" removed", inspect)
				}
			case "enum":
				if had && has && len(difference(x, y)) == 0 && len(difference(y, x)) == 0 {
					continue
				}
				if len(old) == 0 {
					continue
				}
				if len(old) == 1 && len(next) == 1 && has && (!had || len(difference(x, y)) > 0) {
					emit(path, Breaking, "enum tightened", migrate)
				} else {
					emit(path, review, "enum changed", inspect)
				}
			case "default":
				emit(path, review, "default changed", "Set an explicit value to preserve previous behavior.")
			case "kind rules", "x-chalkos-rules":
				emit(path, review, key+" changed", "Test CEL with previous and proposed config, including oldSelf and node facts.")
			case "x-chalkos-ref":
				emit(path, review, "reference changed", "Check target documents and secret keys.")
			case "x-chalkos-embedded-object":
				emit(path, review, "embedded object handling changed", "Check secret redaction and credential access.")
			default:
				if len(old) == 0 && !strings.HasPrefix(key, "x-chalkos-") {
					continue
				}
				// Only the root of a complete union describes all alternatives.
				// Other branch-specific restrictions still need review.
				root := sameField && i == 0
				if key == "required" && root {
					if types(a["type"])["object"] && types(b["type"])["object"] {
						for _, name := range difference(y, x) {
							emit(schema.PropertyPath(path, name.(string)), Breaking, "field now required", migrate)
						}
					}
					continue
				}
				if key == "type" && sameField && (lostNull || !root && bareType(a) && bareType(b)) {
					continue
				}
				if has && (!multiple || root && key == "type") && tightens(key, x, y) {
					emit(path, Breaking, key+" tightened", migrate)
				} else {
					emit(path, review, key+" changed", inspect)
				}
			}
		}
	}
}

// difference returns members of a missing from b, independent of array order.
func difference(a, b any) []any {
	left, _ := a.([]any)
	right, _ := b.([]any)
	var out []any
	for _, v := range left {
		if !slices.ContainsFunc(right, func(w any) bool { return equalJSON(v, w) }) {
			out = append(out, v)
		}
	}
	return out
}

func tightens(key string, x, y any) bool {
	switch key {
	case "type":
		before, after := types(x), types(y)
		for typ := range before {
			if !after[typ] {
				return true
			}
		}
		return false
	case "const":
		return true
	case "forbidden":
		return y == true
	case "uniqueItems":
		return y == true
	case "minimum", "exclusiveMinimum", "minLength", "minItems", "minProperties", "maximum", "exclusiveMaximum", "maxLength", "maxItems", "maxProperties":
		if x == nil {
			return true
		}
		old, ok := x.(json.Number)
		next, valid := y.(json.Number)
		if !ok || !valid {
			return false
		}
		a, ok := new(big.Rat).SetString(old.String())
		b, valid := new(big.Rat).SetString(next.String())
		if !ok || !valid {
			return false
		}
		if strings.HasPrefix(key, "max") || key == "exclusiveMaximum" {
			return b.Cmp(a) < 0
		}
		return b.Cmp(a) > 0
	}
	return false
}

// JSON Schema includes integers in number. A missing type accepts every type.
func types(v any) map[string]bool {
	var names []any
	switch t := v.(type) {
	case string:
		names = []any{t}
	case []any:
		names = t
	default:
		names = []any{"null", "boolean", "object", "array", "number", "string"}
	}
	result := map[string]bool{}
	for _, name := range names {
		result[name.(string)] = true
	}
	if result["number"] {
		result["integer"] = true
	}
	return result
}

// Compare JSON numbers exactly, including nested arrays and objects. Keep
// non-JSON values such as compiled rule annotations structurally comparable.
func equalJSON(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		if x == y {
			return true
		}
		left, lok := new(big.Rat).SetString(x.String())
		right, rok := new(big.Rat).SetString(y.String())
		return lok && rok && left.Cmp(right) == 0
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, equalJSON)
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, equalJSON)
	default:
		return reflect.DeepEqual(a, b)
	}
}
