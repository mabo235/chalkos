package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Redacted holds config documents with every secret value hidden. Only Redact, and the functions
// that read documents Redact wrote, can create one. Code that takes a Redacted therefore never sees
// a secret value. It cannot be redacted twice, because Redact takes plain documents and a Redacted
// does not convert to them. The zero value contains no documents.
type Redacted struct {
	docs Documents
}

// Redact returns docs with the secret values hidden. A Secret's spec.data values are hidden by
// hideValue. The data and stringData values of embedded v1 Secret objects are replaced by their
// SHA-256. Redact needs no schemas, so it hides the same values for any image.
func Redact(docs []Document) Redacted {
	out := make(Documents, len(docs))
	for i, d := range docs {
		d.Object = d.hidden()
		out[i] = d
	}
	return Redacted{docs: out}
}

// RedactedObjects wraps objects that Redact wrote earlier. The caller must make sure that they were
// redacted.
func RedactedObjects(objects []map[string]any) Redacted {
	docs := make(Documents, len(objects))
	for i, obj := range objects {
		docs[i] = FromObject(obj)
	}
	return Redacted{docs: docs}
}

// ParseRedacted reads a stream of documents that Redact wrote earlier, such as a node's served
// config. The caller must make sure that they were redacted.
func ParseRedacted(r io.Reader) (Redacted, error) {
	docs, err := Parse(r)
	if err != nil {
		return Redacted{}, err
	}
	return Redacted{docs: docs}, nil
}

// Documents returns the redacted documents in order. The caller owns the slice, but the objects in
// it are shared.
func (r Redacted) Documents() Documents {
	return slices.Clone(r.docs)
}

// Len returns the number of documents.
func (r Redacted) Len() int { return len(r.docs) }

// Objects returns the documents' objects in order.
func (r Redacted) Objects() []map[string]any {
	out := make([]map[string]any, len(r.docs))
	for i, d := range r.docs {
		out[i] = d.Object
	}
	return out
}

// Defaulted returns r with the schemas' defaults filled in. It gives documents that were delivered
// to another image the meaning they have with this image's defaults. Documents of a kind that
// schemas does not accept are left out, because no rule of this image reads them. The documents
// stay redacted, because the defaults come only from the schemas.
func (r Redacted) Defaulted(schemas *schema.Schemas) Redacted {
	var out Documents
	for _, d := range r.docs {
		filled, err := schemas.Default(d.Object)
		if err != nil {
			continue
		}
		d.Object = filled
		out = append(out, d)
	}
	return Redacted{docs: out}
}

// TranslateRedacted is Translate for redacted documents. They pass the same checks as the
// originals, because secret reference checks only need the keys, and a hidden value keeps its JSON
// type.
func TranslateRedacted(name string, docs Redacted, schemas *schema.Schemas, t Target) (Redacted, identity.Identity, error) {
	set, id, err := Translate(name, docs.docs, schemas, t)
	if err != nil {
		return Redacted{}, identity.Identity{}, err
	}
	return Redacted{docs: set.Documents()}, id, nil
}

// CheckRedacted checks docs like Translate for the image t describes, and returns them with their
// defaults. It leaves out what only a whole node needs: a SystemDisk and the translation. Image
// tests use it.
func CheckRedacted(docs Redacted, schemas *schema.Schemas, t Target) (Redacted, error) {
	if err := t.refuseUnsupported(docs.docs); err != nil {
		return Redacted{}, err
	}
	set, err := checkSet(docs.docs, schemas, false)
	if err != nil {
		return Redacted{}, err
	}
	return Redacted{docs: set.Documents()}, nil
}

// hidden returns the document's object with its secret values hidden.
func (d Document) hidden() map[string]any {
	if d.IsSecret() {
		return hideSecret(d.Object)
	}
	if obj, changed := hideEmbedded(d.Object); changed {
		return obj.(map[string]any)
	}
	return d.Object
}

// hideSecret returns a Secret's object with the values of spec.data hidden by hideValue. If
// spec.data or spec is not an object, it is hidden as a whole.
func hideSecret(obj map[string]any) map[string]any {
	out := maps.Clone(obj)
	spec, ok := obj["spec"].(map[string]any)
	if !ok {
		if v, present := obj["spec"]; present {
			out["spec"] = hideValue(v)
		}
		return out
	}
	spec = maps.Clone(spec)
	if data := spec["data"]; data != nil {
		spec["data"] = hideData(data, hideValue)
	}
	out["spec"] = spec
	return out
}

// secretFields are the fields of an embedded Secret object that contain its values.
var secretFields = []string{"data", "stringData"}

// hideEmbedded returns v with the values of each embedded Secret object hashed, and whether it hid
// any. Parts without a Secret object are shared with v. Values of any type are hashed, so any
// change of one changes the document's hash.
func hideEmbedded(v any) (any, bool) {
	switch v := v.(type) {
	case map[string]any:
		var out map[string]any
		secret := embeddedSecret(v)
		for k, x := range v {
			var hidden any
			changed := false
			switch {
			case secret && slices.Contains(secretFields, k):
				if x != nil {
					hidden, changed = hideData(x, hashValue), true
				}
			default:
				hidden, changed = hideEmbedded(x)
			}
			if changed {
				if out == nil {
					out = maps.Clone(v)
				}
				out[k] = hidden
			}
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, x := range v {
			if hidden, changed := hideEmbedded(x); changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = hidden
			}
		}
		if out == nil {
			return v, false
		}
		return out, true
	}
	return v, false
}

// embeddedSecret reports whether obj is a core v1 Secret. Kubernetes parses both v1 and /v1 as the
// core group. The kind matches in any casing: such a Secret is refused, but its values must still
// not be shown.
func embeddedSecret(obj map[string]any) bool {
	apiVersion, _ := obj["apiVersion"].(string)
	kind, _ := obj["kind"].(string)
	return strings.TrimPrefix(apiVersion, "/") == "v1" && strings.EqualFold(kind, "Secret")
}

// SecretField reports whether the field of d at path contains values that Redact replaces, or is
// such a value. The path consists of keys and decimal list indexes.
func SecretField(d Document, path []string) bool {
	if d.IsSecret() {
		return len(path) >= 2 && path[0] == "spec" && path[1] == "data"
	}
	var v any = d.Object
	for _, p := range path {
		switch n := v.(type) {
		case map[string]any:
			if embeddedSecret(n) && slices.Contains(secretFields, p) {
				return true
			}
			v = n[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(n) {
				return false
			}
			v = n[i]
		default:
			return false
		}
	}
	return false
}

// hideData hides the data of a Secret or an embedded Secret object. It applies leaf to each value
// of an object, and hides data that is not an object as a whole.
func hideData(data any, leaf func(any) any) any {
	m, ok := data.(map[string]any)
	if !ok {
		return leaf(data)
	}
	hidden := make(map[string]any, len(m))
	for k, v := range m {
		hidden[k] = leaf(v)
	}
	return hidden
}

// hashValue returns the hex SHA-256 of v. A string is hashed as it is, any other value as its JSON.
func hashValue(v any) any {
	s, isString := v.(string)
	if !isString {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// hideValue hides a Secret value. A string becomes its SHA-256, and anything else becomes the zero
// value of its JSON type. A schema therefore refuses the hidden document just as it would the
// original.
func hideValue(v any) any {
	switch v := v.(type) {
	case string:
		return hashValue(v)
	case bool:
		return false
	case json.Number, float64, float32, int, int64, int32, uint, uint64, uint32:
		return json.Number("0")
	case []any:
		return []any{}
	case map[string]any:
		return map[string]any{}
	}
	return nil
}

// HidesSecrets reports whether Redact hides values of d. That is the case for a Secret and for a
// document that embeds core v1 Secret objects with values. A redacted copy of such a document is
// not complete.
func (d Document) HidesSecrets() bool {
	if d.IsSecret() {
		return true
	}
	_, changed := hideEmbedded(d.Object)
	return changed
}
