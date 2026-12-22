// Package secretsource resolves the sources of Secret documents. A Secret's spec.sources refers to
// values by provider URI, and a Resolver reads them. chalkctl has a Resolver for file://, sops://
// and age://, the controller one for kubernetes://. The package itself goes through a node's
// documents and knows no provider.
package secretsource

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Resolver reads the values that the sources of Secret documents refer to. It belongs to one
// command or reconcile, whose context ends its reads. It may cache values for other nodes that use
// the same source.
type Resolver interface {
	// Value returns the value for the source uri. file is the fleet file that declares the Secret,
	// and relative paths resolve against its directory. It is empty for documents that do not come
	// from a file.
	Value(uri, file string) (string, error)
	// Placeholder reports whether a validation that decrypts nothing should use uri itself as the
	// value, without reading the source. chalkctl does this for sops:// and age:// sources.
	Placeholder(uri string) bool
}

// ErrNoResolver is returned by Resolve if a Secret has sources but there is no Resolver.
var ErrNoResolver = errors.New("the Secret documents take values from sources, and no resolver reads them")

// Resolve returns a copy of nc in which r has resolved the sources of the Secret documents into
// their spec.data. nc is not changed.
//
// With placeholders, sources that r.Placeholder accepts are not read. Their keys get the source's
// URI as the value. encrypted lists these keys for each Secret, as "Secret bgp keys other and
// password".
func Resolve(nc *fleet.NodeConfig, r Resolver, placeholders bool) (_ *fleet.NodeConfig, encrypted []string, _ error) {
	resolved := *nc
	resolved.Documents = slices.Clone(nc.Documents)
	for i, doc := range resolved.Documents {
		if !doc.IsSecret() {
			continue
		}
		spec, _ := doc.Object["spec"].(map[string]any)
		rawSources, present := spec["sources"]
		if !present {
			continue
		}
		if r == nil {
			return nil, nil, ErrNoResolver
		}
		filename := nc.DocumentPath(doc.ID())
		where := fmt.Sprintf("%s: Secret %q", filename, doc.Name)
		sources, ok := rawSources.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("%s: spec.sources must map keys to provider URIs", where)
		}
		doc.Object = schema.DeepCopy(doc.Object).(map[string]any)
		spec = doc.Object["spec"].(map[string]any)
		data, ok := spec["data"].(map[string]any)
		if !ok {
			if _, present := spec["data"]; present {
				return nil, nil, fmt.Errorf("%s: spec.data must map keys to strings", where)
			}
			data = make(map[string]any)
		}
		var placeheld []string
		for _, key := range slices.Sorted(maps.Keys(sources)) {
			if _, present := data[key]; present {
				return nil, nil, fmt.Errorf("%s: key %q is defined in both spec.data and spec.sources", where, key)
			}
			value, ok := sources[key].(string)
			if !ok {
				return nil, nil, fmt.Errorf("%s: source for key %q must be a provider URI", where, key)
			}
			if placeholders && r.Placeholder(value) {
				data[key] = value
				placeheld = append(placeheld, key)
				continue
			}
			resolvedValue, err := r.Value(value, filename)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: resolve key %q: %w", where, key, err)
			}
			data[key] = resolvedValue
		}
		switch len(placeheld) {
		case 0:
		case 1:
			encrypted = append(encrypted, fmt.Sprintf("Secret %s key %s", doc.Name, placeheld[0]))
		default:
			encrypted = append(encrypted, fmt.Sprintf("Secret %s keys %s", doc.Name, strs.And(placeheld)))
		}
		spec["data"] = data
		delete(spec, "sources")
		resolved.Documents[i] = doc
	}
	return &resolved, encrypted, nil
}
