package config

import "github.com/chalkos-dev/chalkos/pkg/schema"

// walk calls schema.Walk on d from the document's root. Without schemas it does nothing.
func walk(d Document, schemas *schema.Schemas, visit func(schema.Node) bool) {
	if schemas != nil {
		schemas.Walk(d.APIVersion, d.Kind, d.Object, visit)
	}
}
