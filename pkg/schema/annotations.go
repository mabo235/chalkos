package schema

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/networkdschema"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// The x-chalkos-* keywords in a kind's schema. compile decodes them strictly and refuses malformed
// or unknown ones. An error in an image's schemas therefore shows up when the image loads them, not
// during a delivery.
const (
	// kindKeyword is on the root and describes the kind: {group, version, kind, multiple, withheld,
	// rules}.
	kindKeyword = "x-chalkos-kind"
	// refKeyword marks a field that refers to a document: {apiVersion, kind, reserved, key, port}.
	refKeyword = "x-chalkos-ref"
	// uniqueKeyword lists the values of a field, or of a kind's spec, that must not repeat.
	uniqueKeyword = "x-chalkos-unique"
	// rulesKeyword lists a field's change rules.
	rulesKeyword = "x-chalkos-rules"
	// embeddedObjectKeyword is true on an object in a spec that has its own apiVersion, kind and
	// metadata, such as a Kubernetes manifest. The object may be a Secret.
	embeddedObjectKeyword = "x-chalkos-embedded-object"
	// fixedKeyword marks a field that must have the same value on every node of a cluster. Its
	// value is FixedCluster.
	fixedKeyword = "x-chalkos-fixed"
	// networkdSectionKeyword and networkdKeyKeyword have the systemd spelling of a section and a
	// key of a networkd unit. They are on the section's field in the spec and on the key's field in
	// the section.
	networkdSectionKeyword = networkdschema.SectionKeyword
	networkdKeyKeyword     = networkdschema.KeyKeyword
)

// FixedCluster is the value of x-chalkos-fixed. The field has the same value on every node of a
// cluster, such as the cluster's DNS domain.
const FixedCluster = "cluster"

// Annotations are the decoded x-chalkos-* keywords of a schema node. They are zero for a node
// without any.
type Annotations struct {
	// KindRules are the rules of the kind over its documents, from x-chalkos-kind. Only the root of
	// a kind's schema has them.
	KindRules []Rule
	// Ref is the document a field refers to, from x-chalkos-ref.
	Ref *Ref
	// Unique are the declarations of x-chalkos-unique.
	Unique []Unique
	// Rules are the field's change rules, from x-chalkos-rules.
	Rules []Rule
	// EmbeddedObject is true if the node is an embedded object, from x-chalkos-embedded-object.
	EmbeddedObject bool
	// Fixed is FixedCluster for a field that must be the same on every node of a cluster, from
	// x-chalkos-fixed. Otherwise it is empty.
	Fixed string
	// NetworkdSection and NetworkdKey are the systemd names of a networkd section and key.
	NetworkdSection, NetworkdKey string
}

// Ref is a field's x-chalkos-ref. APIVersion and Kind are those of the documents it refers to.
// Reserved are names with a special meaning, which refer to no document. Key is set if the field
// also selects a key of a Secret, as a secretRef does. Port is set if it also selects a port of an
// Endpoint, as an endpointRef does.
type Ref struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Reserved   []string `json:"reserved"`
	Key        bool     `json:"key"`
	Port       bool     `json:"port"`
}

// Unique is an x-chalkos-unique declaration. The values must not repeat within one list (Across is
// "list") or among all documents of the kind (Across is "kind"). The compared key is the value
// normalised with As. If By is set, it is the tuple of those fields, each normalised with its own
// As.
type Unique struct {
	Across string     `json:"across"`
	By     []KeyField `json:"by"`
	As     string     `json:"as"`
	Hint   string     `json:"hint"`
}

// KeyField is one field in the tuple of a uniqueness declaration, with its normaliser.
type KeyField struct {
	Field string `json:"field"`
	As    string `json:"as"`
}

// Normalisers are the names of the normalisers that a uniqueness declaration may use. pkg/config
// implements them.
var Normalisers = constants.Normalisers

// Takes is what is needed to make a change that a rule refuses.
type Takes string

const (
	// Refuse: the change is not possible. The message says what to do instead.
	Refuse Takes = "refuse"
	// Reset: chalkctl storage reset makes the change.
	Reset Takes = "reset"
	// Reinstall: only a reinstall of the node makes the change.
	Reinstall Takes = "reinstall"
)

// Rule is a change rule in a schema, from a field's x-chalkos-rules or from the rules in
// x-chalkos-kind.
type Rule struct {
	// Rule is a CEL expression that is true for every change the image accepts.
	Rule string `json:"rule"`
	// Message says why a change is refused and what to do instead. MessageExpression is CEL that
	// gives this message. If it fails, Message is used.
	Message           string `json:"message,omitempty"`
	MessageExpression string `json:"messageExpression,omitempty"`
	// Takes defaults to Refuse.
	Takes Takes `json:"takes,omitempty"`
	// Reason is the reason a client gets with a refusal by the rule, as NAME or domain/NAME. A bare
	// NAME is in the API group of the rule's kind. It is empty if there is no reason.
	Reason string `json:"reason,omitempty"`
	// Description says what the rule protects. It is for the reference pages and for errors about
	// the rule. The rule itself cannot read it.
	Description string `json:"description,omitempty"`
}

// kindDecl is the x-chalkos-kind of a schema's root.
type kindDecl struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Kind     string `json:"kind"`
	Multiple bool   `json:"multiple"`
	Withheld bool   `json:"withheld"`
	Rules    []Rule `json:"rules"`
}

// ext is what compile attaches to every node of a compiled schema: its decoded annotations, and its
// keywords as written in the file.
type ext struct {
	ann      Annotations
	keywords map[string]any
}

// Validate accepts everything, because the annotations do not affect whether a document is valid.
func (*ext) Validate(*jsonschema.ValidatorContext, any) {}

// extOf returns the ext that compile attached to s, or nil if s was not compiled by this package.
func extOf(s *jsonschema.Schema) *ext {
	for _, e := range s.Extensions {
		if x, ok := e.(*ext); ok {
			return x
		}
	}
	return nil
}

// AnnotationsOf returns the annotations of the compiled schema node s. For a node with $ref these
// are the annotations of the target, because compile refuses annotations beside $ref.
func AnnotationsOf(s *jsonschema.Schema) Annotations {
	if x := extOf(Resolve(s)); x != nil {
		return x.ann
	}
	return Annotations{}
}

// KeywordsOf returns the keywords of the compiled schema node s as written in its file, with
// numbers as json.Number. For a node with $ref it returns the target's keywords, overridden by
// those beside the $ref. It returns nil if s was not compiled by this package. The caller must not
// change the result.
func KeywordsOf(s *jsonschema.Schema) map[string]any {
	x := extOf(s)
	if x == nil {
		return nil
	}
	if s.Ref == nil {
		return x.keywords
	}
	merged := maps.Clone(KeywordsOf(s.Ref))
	if merged == nil {
		merged = map[string]any{}
	}
	for k, v := range x.keywords {
		if k != "$ref" {
			merged[k] = v
		}
	}
	return merged
}

// vocabulary returns the x-chalkos-* keywords as a vocabulary for the compiler, which decodes them
// on each schema object. roots are the root objects of the schema files. Only they may have
// x-chalkos-kind, which compile decodes itself before it compiles the file.
func vocabulary(roots map[uintptr]bool) *jsonschema.Vocabulary {
	return &jsonschema.Vocabulary{
		URL: "https://chalkos.dev/vocab/annotations",
		Compile: func(_ *jsonschema.CompilerContext, obj map[string]any) (jsonschema.SchemaExt, error) {
			ann, err := decodeAnnotations(obj, roots[mapID(obj)])
			if err != nil {
				return nil, &annotationError{obj: obj, err: err}
			}
			return &ext{ann: ann, keywords: obj}, nil
		},
	}
}

func mapID(m map[string]any) uintptr { return uintptr(reflect.ValueOf(m).UnsafePointer()) }

// decodeAnnotations decodes the x-chalkos-* keywords of a schema object. root is true for the root
// of a file. Its x-chalkos-kind is skipped here, because kindOf decodes it.
func decodeAnnotations(obj map[string]any, root bool) (Annotations, error) {
	var a Annotations
	var errs []error
	_, hasRef := obj["$ref"]
	for _, name := range slices.Sorted(maps.Keys(obj)) {
		if !strings.HasPrefix(name, "x-chalkos-") {
			continue
		}
		// A node with $ref only has the annotations of its target.
		if hasRef {
			errs = append(errs, fmt.Errorf("%s beside $ref: a node with $ref has the annotations of the schema it refers to, so the keyword belongs there", name))
			continue
		}
		v := obj[name]
		var err error
		switch name {
		case kindKeyword:
			if !root {
				err = errors.New("only a schema's root declares its kind")
			}
		case refKeyword:
			a.Ref, err = decodeRef(v)
		case uniqueKeyword:
			a.Unique, err = decodeUnique(v)
		case rulesKeyword:
			a.Rules, err = decodeRules(v)
		case embeddedObjectKeyword:
			if v != true {
				err = errors.New("is not true")
			}
			a.EmbeddedObject = true
		case fixedKeyword:
			if v != FixedCluster {
				err = fmt.Errorf("is not %q", FixedCluster)
			}
			a.Fixed = FixedCluster
		case networkdSectionKeyword:
			a.NetworkdSection, err = nonEmptyString(v)
		case networkdKeyKeyword:
			a.NetworkdKey, err = nonEmptyString(v)
		default:
			err = errors.New("is no keyword of chalkos's")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return a, errors.Join(errs...)
}

// decodeStrict decodes the value of a keyword into out and refuses unknown keys.
func decodeStrict(v any, out any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return jsonfile.DecodeStrict(data, out)
}

func decodeRef(v any) (*Ref, error) {
	var r Ref
	if err := decodeStrict(v, &r); err != nil {
		return nil, err
	}
	if r.APIVersion == "" || r.Kind == "" {
		return nil, errors.New("names no apiVersion or no kind")
	}
	return &r, nil
}

// decodeUnique decodes uniqueness declarations. It refuses unknown keys, an across other than kind
// and list, and normalisers that are not in Normalisers.
func decodeUnique(v any) ([]Unique, error) {
	var decls []Unique
	if err := decodeStrict(v, &decls); err != nil {
		return nil, err
	}
	for _, d := range decls {
		if d.Across != "kind" && d.Across != "list" {
			return nil, fmt.Errorf("across %q is neither kind nor list", d.Across)
		}
		as := []string{d.As}
		for _, f := range d.By {
			if f.Field == "" {
				return nil, errors.New("a member of by names no field")
			}
			as = append(as, f.As)
		}
		for _, n := range as {
			if n != "" && !slices.Contains(Normalisers, n) {
				return nil, fmt.Errorf("the normaliser %q is none of %s", n, strings.Join(Normalisers, ", "))
			}
		}
	}
	return decls, nil
}

// decodeRules decodes rules and refuses unknown keys. takesOf checks and completes their takes.
func decodeRules(v any) ([]Rule, error) {
	var rules []Rule
	if err := decodeStrict(v, &rules); err != nil {
		return nil, err
	}
	return rules, takesOf(rules)
}

// takesOf checks the takes and the reason of each rule. It sets a missing takes to Refuse.
func takesOf(rules []Rule) error {
	for i := range rules {
		if r := rules[i].Reason; r != "" {
			if _, err := reason.ParseRule(r); err != nil {
				return err
			}
		}
		switch rules[i].Takes {
		case "":
			rules[i].Takes = Refuse
		case Refuse, Reset, Reinstall:
		default:
			return fmt.Errorf("takes %q is none of refuse, reset and reinstall", rules[i].Takes)
		}
	}
	return nil
}

func nonEmptyString(v any) (string, error) {
	s, _ := v.(string)
	if s == "" {
		return "", errors.New("is not a non-empty string")
	}
	return s, nil
}

// annotationError is the error for a malformed annotation on the schema object obj.
type annotationError struct {
	obj map[string]any
	err error
}

func (e *annotationError) Error() string { return e.err.Error() }

// locate adds the position of the schema object in doc to an annotationError, as a JSON pointer. It
// returns any other error unchanged.
func locate(err error, doc any) error {
	ae, ok := errors.AsType[*annotationError](err)
	if !ok {
		return err
	}
	at, ok := pointerTo(doc, mapID(ae.obj), "")
	if !ok {
		at = "an unknown location"
	}
	return fmt.Errorf("at '%s': %w", cmp.Or(at, "/"), ae.err)
}

// pointerTo searches v for the object with the given identity and returns its JSON pointer. at is
// the pointer of v.
func pointerTo(v any, id uintptr, at string) (string, bool) {
	switch v := v.(type) {
	case map[string]any:
		if mapID(v) == id {
			return at, true
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			esc := strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
			if p, ok := pointerTo(v[k], id, at+"/"+esc); ok {
				return p, true
			}
		}
	case []any:
		for i, item := range v {
			if p, ok := pointerTo(item, id, at+"/"+strconv.Itoa(i)); ok {
				return p, true
			}
		}
	}
	return "", false
}
