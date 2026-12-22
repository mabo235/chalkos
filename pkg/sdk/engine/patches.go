package engine

import (
	"fmt"
	"maps"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// mergePatch returns dst with the RFC 7386 merge patch applied. null deletes a field, an object is
// merged into the existing one, and any other value replaces it. dst is not changed.
func mergePatch(dst, patch map[string]any) map[string]any {
	out := maps.Clone(dst)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range patch {
		switch v := v.(type) {
		case nil:
			delete(out, k)
		case map[string]any:
			sub, _ := out[k].(map[string]any)
			out[k] = mergePatch(sub, v)
		default:
			out[k] = v
		}
	}
	return out
}

// IntermediateDocuments returns the documents for a stage whose config is given as merge patches.
// Each patch is merged into the document of its kind and name in running, the documents the node
// runs.
//
// The running documents are redacted. If one hides its values, the desired document is used
// instead, or none if there is no desired one. A patch is refused if the node does not run its
// document or if the document hides its values.
func IntermediateDocuments(running config.Redacted, desired []config.Document, patches []orchestration.StagePatch) ([]config.Document, error) {
	type key struct{ kind, name string }
	want := map[key]config.Document{}
	for _, d := range desired {
		want[key{d.Kind, d.Name}] = d
	}
	byKey := map[key]orchestration.StagePatch{}
	for _, p := range patches {
		byKey[key{p.Kind, p.Name}] = p
	}
	var out []config.Document
	found := map[key]bool{}
	for _, d := range running.Documents() {
		k := key{d.Kind, d.Name}
		p, patched := byKey[k]
		found[k] = patched
		if d.HidesSecrets() {
			if patched {
				return nil, fmt.Errorf("a patch of %s %s, whose values the node does not show", p.Kind, p.Name)
			}
			if w, ok := want[k]; ok {
				out = append(out, w)
			}
			continue
		}
		if patched {
			d = config.FromObject(mergePatch(d.Object, p.Patch))
		}
		out = append(out, d)
	}
	for _, p := range patches {
		if !found[key{p.Kind, p.Name}] {
			return nil, fmt.Errorf("a patch of %s %s, which the node does not run", p.Kind, p.Name)
		}
	}
	return out, nil
}
