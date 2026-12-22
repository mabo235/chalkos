package kinddiff

import (
	"maps"
	"slices"
)

type fieldSummary struct {
	single   bool
	nullable bool
}

// WalkSchema visits an anyOf before its alternatives. When no branches
// remain, the next node starts an independent schema at the same path.
// Only the roots account for all restrictions on their nested branches.
func summarize(nodes []map[string]any) fieldSummary {
	var roots, pending int
	var nullable bool
	for _, node := range nodes {
		if pending == 0 {
			roots++
			nullable = nullable || node["accepts null"] == true
		} else {
			pending--
		}
		branches, _ := node["anyOf"].(int)
		pending += branches
	}
	return fieldSummary{single: roots == 1 && pending == 0, nullable: nullable}
}

// Only bare type alternatives can change position without changing
// which values a branch's other keywords constrain.
func bareType(node map[string]any) bool {
	for key := range node {
		if key != "type" && key != "accepts null" {
			return false
		}
	}
	return true
}

// Normalize from leaves to root. Each completed subtree occupies one
// stack entry, so siblings stay separate even when their depths differ.
func normalizeUnion(nodes []map[string]any) {
	if len(nodes) < 2 || !summarize(nodes).single {
		return
	}
	var stack []map[string]any
	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		n, _ := node["anyOf"].(int)
		if n > 0 {
			children := stack[len(stack)-n:]
			projectUnion(node, children)
			stack = stack[:len(stack)-n]
		}
		stack = append(stack, node)
	}
}

// A type must satisfy the parent and at least one branch. A restriction
// from the only branch accepting that type applies to the whole field.
// Never promote a restriction from one of several overlapping branches.
func projectUnion(parent map[string]any, children []map[string]any) {
	allowed := types(parent["type"])
	byType := map[string][]map[string]any{}
	for _, child := range children {
		if child["forbidden"] == true {
			continue
		}
		for name := range types(child["type"]) {
			if allowed[name] {
				byType[name] = append(byType[name], child)
			}
		}
	}
	var names []any
	for _, name := range slices.Sorted(maps.Keys(byType)) {
		if name == "integer" && len(byType["number"]) > 0 {
			continue
		}
		names = append(names, name)
	}
	parent["type"] = names
	if branches := byType["string"]; len(branches) == 1 {
		child := branches[0]
		for _, key := range []string{"pattern", "format"} {
			if value, ok := child[key]; ok && parent[key] == nil {
				parent[key] = value
				delete(child, key)
			}
		}
	}
	if branches := byType["object"]; len(branches) == 1 {
		child := branches[0]
		if required, ok := child["required"].([]any); ok {
			existing, _ := parent["required"].([]any)
			parent["required"] = append(slices.Clone(existing), difference(required, existing)...)
			delete(child, "required")
		}
	}
}
