// Package render has helpers for output renderers written in Go, such as those of a flavor. It
// reads the documents of the renderer's input and formats their values for systemd unit files.
//
// It distinguishes two kinds of errors. A refusal is about a field of a document. An internal error
// comes from a guard and means a bug in chalkd or its input, not in the config. The schemas, rules
// and validators already refuse such values before chalkd renders. The guards make sure that an
// output still does not panic, contain syntax injected by a value, or fail to load.
//
// Apart from refusals, the package uses only the standard library, so that renderers stay small.
package render

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/refusals"
)

// checked is the ending of every internal error.
const checked = "; chalkd checks the config against the schemas, the rules and the validators before it renders"

// internalError is the error of a guard.
type internalError struct{ text string }

func (e *internalError) Error() string { return "internal error: " + e.text }

// InternalErrorf returns an internal error with the formatted message. It supports %w.
func InternalErrorf(format string, args ...any) error {
	return &internalError{fmt.Errorf(format, args...).Error() + checked}
}

// IsInternal reports whether err contains an error that is not a refusal, such as a guard's. A
// check that collects refusals must stop at such an error.
func IsInternal(err error) bool {
	_, others := refusals.Split(err)
	return len(others) > 0
}

// Within prefixes err with what. It leaves a refusal unchanged, because that already includes its
// document. For an internal error, "internal error:" stays in front.
func Within(what string, err error) error {
	if _, ok := errors.AsType[*refusals.Error](err); ok {
		return err
	}
	if e, ok := err.(*internalError); ok {
		return &internalError{what + ": " + e.text}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// MustGet returns the value in byName for a document of the kind that is referenced by name. chalkd
// checks all references marked in the schemas before it renders. A missing name is therefore a bug
// in chalkd or the input, not an error in the config.
func MustGet[V any](byName map[string]V, kind, name string) (V, error) {
	v, ok := byName[name]
	if !ok {
		return v, &internalError{fmt.Sprintf("the input holds no %s %q, which a reference names; chalkd checks references before it renders", kind, name)}
	}
	return v, nil
}

// Named is the spec of a document together with the document's name.
type Named[T any] struct {
	Name string
	Spec T
}

// ByName returns the specs of docs, keyed by the names of their documents.
func ByName[T any](docs []Named[T]) map[string]T {
	m := make(map[string]T, len(docs))
	for _, d := range docs {
		m[d.Name] = d.Spec
	}
	return m
}

// DocumentName returns the name of doc, to be used as a file name. The schema of every kind forbids
// / and a leading dot in metadata.name. A name that would leave the output's directory is therefore
// an internal error.
func DocumentName(kind string, doc map[string]any) (string, error) {
	meta, _ := doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" || strings.ContainsAny(name, "/\x00") || name == "." || name == ".." {
		return "", InternalErrorf("a %s document has no name to name its file by", kind)
	}
	return name, nil
}

// OneOrMany returns the values of a field that takes one value or a list, such as a section or a
// key of a networkd document.
func OneOrMany(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return []any{v}
}

// ItemPath returns the path of the i-th value that OneOrMany returns for v, the field at base. It
// is base for a single value and base[i] for an item of a list.
func ItemPath(base string, v any, i int) string {
	if _, ok := v.([]any); ok {
		return fmt.Sprintf("%s[%d]", base, i)
	}
	return base
}

// UnitValue formats v for a systemd unit file. v comes from an input decoded with json.Number. The
// schemas already allow only strings without line breaks, integers and booleans. This is checked
// again here, because a line break would end the key and let the rest of the value set other keys
// or sections.
func UnitValue(v any) (string, error) {
	switch v := v.(type) {
	case string:
		if strings.ContainsAny(v, "\n\r") {
			return "", InternalErrorf("a value cannot span lines")
		}
		return v, nil
	case bool:
		// Same format as toOption in NixOS's systemd-lib.
		return strconv.FormatBool(v), nil
	case json.Number:
		return v.String(), nil
	default:
		return "", InternalErrorf("%v is not a string, number or boolean", v)
	}
}
