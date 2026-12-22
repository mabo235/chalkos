// Package refusals defines how an output's renderer or a validator reports what it refuses in a
// node's documents. The program prints one JSON object on standard output:
//
//	{"refusals": [{"kind": "BGPPeer", "name": "fabric", "path": "spec.interfaces", "message": "..."}]}
//
// Each refusal identifies a field by the kind and name of its document and its path. chalkd reports
// it as "<Kind>/<name>: <path>: <message>". Standard error goes only to the node's journal, because
// it may contain the documents.
//
// A refusal cannot contain a secret's value. The program reads the documents without the Secrets,
// and other secret values are hashed.
package refusals

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/chalkos-dev/chalkos/pkg/constants"
)

// A Refusal says which field of a document a program refuses, and why.
type Refusal struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

// String returns the refusal as chalkd reports it: "<Kind>/<name>: <path>: <message>". The path is
// left out if the whole document is refused. A refusal without a document, such as that of a kind's
// rule, is only the message, which then says what it is about.
func (r Refusal) String() string {
	if where := r.Where(); where != "" {
		return where + ": " + r.Message
	}
	return r.Message
}

// Where returns the part of String before the message: "<Kind>/<name>: <path>", or "<Kind>/<name>"
// for a whole document. It is empty without a document.
func (r Refusal) Where() string {
	switch {
	case r.Name == "":
		return ""
	case r.Path == "":
		return r.Kind + "/" + r.Name
	}
	return r.Kind + "/" + r.Name + ": " + r.Path
}

// An Error is a refusal as a Go error. Code around a check must pass it on unchanged. All programs
// that share the check then report the same refusal, and chalkd shows it once.
type Error struct{ Refusal }

func (e *Error) Error() string { return e.String() }

// Errorf returns an Error for the field at path in the document kind/name. path looks like
// spec.interfaces or spec.terms[0].match. The message should say what is wrong and how to fix it.
func Errorf(kind, name, path, format string, args ...any) error {
	return &Error{Refusal{Kind: kind, Name: name, Path: path, Message: fmt.Sprintf(format, args...)}}
}

// Split walks err's tree and returns the refusals of all Errors, each once and in errors.As order,
// and the errors that contain no Error. Text that a %w adds around an Error is dropped, because the
// Error already includes its document and field.
func Split(err error) ([]Refusal, []error) {
	var rs []Refusal
	var others []error
	var walk func(error)
	walk = func(err error) {
		switch e := err.(type) {
		case nil:
		case *Error:
			if !slices.Contains(rs, e.Refusal) {
				rs = append(rs, e.Refusal)
			}
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			if inner := e.Unwrap(); inner != nil && holdsError(inner) {
				walk(inner)
			} else {
				others = append(others, err)
			}
		default:
			others = append(others, err)
		}
	}
	walk(err)
	return rs, others
}

// holdsError reports whether err's tree contains an Error.
func holdsError(err error) bool {
	_, ok := errors.AsType[*Error](err)
	return ok
}

// DocumentName matches a valid document name. The schema of every kind applies it to metadata.name.
var DocumentName = constants.DocumentName

var (
	// kind matches the name of a kind, as a schema declares it.
	kind = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	// path matches the path of a field: names, dots and list indices. It allows no spaces or
	// colons, so that the reported line is unambiguous.
	path = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+|\[[0-9]+\])*$`)
)

// Unprintable reports whether c could break the reported line, control the operator's terminal or
// reorder the text around it. These are the C0 and C1 control characters, including line breaks and
// CSI, DEL, and bidirectional controls such as U+202E.
func Unprintable(c rune) bool {
	return unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c)
}

// Printable returns s with every Unprintable rune replaced by a space.
func Printable(s string) string {
	return strings.Map(func(c rune) rune {
		if Unprintable(c) {
			return ' '
		}
		return c
	}, s)
}

// Check returns an error if the refusal does not fit the format. The kind, the document name and
// the path must be valid. The message must not be empty, longer than MaxMessage bytes or contain an
// Unprintable rune.
func (r Refusal) Check() error {
	switch {
	case !kind.MatchString(r.Kind):
		return fmt.Errorf("kind %q is no kind", r.Kind)
	case !DocumentName.MatchString(r.Name):
		return fmt.Errorf("name %q is no document name", r.Name)
	case !path.MatchString(r.Path):
		return fmt.Errorf("path %q is no field's path", r.Path)
	case strings.TrimSpace(r.Message) == "":
		return errors.New("the message is empty")
	case len(r.Message) > MaxMessage:
		return fmt.Errorf("the message holds more than %d bytes", MaxMessage)
	case strings.ContainsFunc(r.Message, Unprintable):
		return errors.New("the message holds a control character")
	}
	return nil
}

// Report is what a program prints. It has no refusals if the program accepts the config.
type Report struct {
	Refusals []Refusal `json:"refusals"`
}

// MaxReport limits the output of one program, and MaxMessage the message of one refusal, both in
// bytes. The refusal of a delivery combines the refusals of all outputs, so its total length is not
// limited by these.
const (
	MaxReport  = 64 << 10
	MaxMessage = 1 << 10
)

// Parse reads the output of a program: either nothing or exactly one Report, at most MaxReport
// bytes long. It returns each refusal once, in the printed order. An error quotes at most the
// invalid kind, name or path.
func Parse(data []byte) ([]Refusal, error) {
	if len(data) > MaxReport {
		return nil, fmt.Errorf("it holds more than %d bytes", MaxReport)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, errors.New("it is no report of refusals")
	}
	if len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 {
		return nil, errors.New("it holds more after its report of refusals")
	}
	rep, ok := fields(raw, "refusals")
	var items []json.RawMessage
	if !ok || json.Unmarshal(rep["refusals"], &items) != nil || items == nil {
		return nil, errors.New("it is no report of refusals")
	}
	var out []Refusal
	for i, item := range items {
		r, err := parseRefusal(item)
		if err == nil {
			err = r.Check()
		}
		if err != nil {
			return nil, fmt.Errorf("refusal %d: %w", i+1, err)
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// parseRefusal reads one refusal of a report. It must be an object with exactly the four string
// fields, spelled as in Refusal's tags.
func parseRefusal(raw json.RawMessage) (Refusal, error) {
	var r Refusal
	f, ok := fields(raw, "kind", "name", "path", "message")
	for _, x := range []struct {
		key string
		to  *string
	}{{"kind", &r.Kind}, {"name", &r.Name}, {"path", &r.Path}, {"message", &r.Message}} {
		if ok && json.Unmarshal(f[x.key], x.to) != nil {
			ok = false
		}
	}
	if !ok {
		return Refusal{}, errors.New("it is no refusal")
	}
	return r, nil
}

// fields returns the values of the JSON object raw by key. It returns false unless the object has
// exactly the given keys, each once. The comparison is case-sensitive, unlike when encoding/json
// decodes into a struct.
func fields(raw json.RawMessage, keys ...string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		key, isString := t.(string)
		if err != nil || !isString || !slices.Contains(keys, key) {
			return nil, false
		}
		if _, dup := out[key]; dup {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out[key] = v
	}
	return out, len(out) == len(keys)
}

// Encode returns the report of rs as a program prints it, on one line.
func Encode(rs []Refusal) ([]byte, error) {
	if rs == nil {
		rs = []Refusal{}
	}
	data, err := json.Marshal(Report{Refusals: rs})
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Message returns chalkd's message for a config refused with rs, which may come from several
// programs. It is "the config is refused: " followed by the String of each refusal, each once and
// joined by "; ".
func Message(rs []Refusal) string {
	var lines []string
	for _, r := range rs {
		if s := r.String(); !slices.Contains(lines, s) {
			lines = append(lines, s)
		}
	}
	return "the config is refused: " + strings.Join(lines, "; ")
}
