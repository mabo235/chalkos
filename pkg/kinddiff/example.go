package kinddiff

import (
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Example is the result of validating one saved document against each image. It only discloses
// schema field paths, and never values, map keys or validation errors.
type Example struct {
	Source         string   `json:"source"`
	Kind           string   `json:"kind"`
	PreviousValid  bool     `json:"previousValid"`
	CandidateValid bool     `json:"candidateValid"`
	Changed        []string `json:"changed"`
}

// Evaluate applies each image's defaults independently to the original document.
// It checks schema acceptance only. Cross-document references and CEL need a full validation.
func Evaluate(previous, candidate *schema.Schemas, source string, d config.Document) Example {
	a, oldErr := previous.Fill(d.Object)
	b, newErr := candidate.Fill(d.Object)
	result := Example{source, d.APIVersion + "/" + d.Kind, oldErr == nil, newErr == nil, []string{}}
	if oldErr != nil || newErr != nil {
		return result
	}
	docs := config.Redact([]config.Document{config.FromObject(a), config.FromObject(b)}).Documents()
	if equalJSON(docs[0].Object, docs[1].Object) {
		return result
	}
	paths := map[string]bool{}
	for _, s := range []*schema.Schemas{previous, candidate} {
		s.WalkSchema(d.APIVersion, d.Kind, func(n schema.Node) bool {
			if _, ok := n.Keywords()["default"]; ok {
				paths[n.Path] = true
			}
			return true
		})
	}
	before := defaults(previous, docs[0], paths)
	after := defaults(candidate, docs[1], paths)
	for _, path := range keys(before, after) {
		if !equalJSON(before[path], after[path]) {
			result.Changed = append(result.Changed, path)
		}
	}
	if len(result.Changed) == 0 {
		result.Changed = append(result.Changed, "$")
	}
	return result
}

// Group values under the schema's list and map placeholders.
func defaults(s *schema.Schemas, d config.Document, paths map[string]bool) map[string]map[string]any {
	out := map[string]map[string]any{}
	s.Walk(d.APIVersion, d.Kind, d.Object, func(n schema.Node) bool {
		path := schema.FieldPath(n.Field)
		if !paths[path] {
			return true
		}
		if out[path] == nil {
			out[path] = map[string]any{}
		}
		out[path][n.Path] = n.Value
		return true
	})
	return out
}
