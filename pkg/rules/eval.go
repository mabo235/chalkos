package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/refusals"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Facts returns the node's facts by name. A fact is nil if the node has none, for example because
// it does not declare the fact. A node loads each fact once, when the first rule reads it.
type Facts interface {
	Fact(name string) (any, error)
}

// Input is what rules are evaluated against.
type Input struct {
	// Documents is the delivered config with its schema defaults.
	Documents config.Redacted
	// Old is the config it replaces, with its schema defaults. It is empty if there is none, as in
	// an install. Field rules that read oldSelf then do not run, and the rules of kinds see no
	// oldDocuments.
	Old config.Redacted
	// Node is the node's name in the cluster files, which is also in its node certificate. Rules
	// read it as node.name. node.addresses comes from the static addresses in Documents.
	Node string
	// Facts is nil where facts cannot be read, as in chalkctl. Rules that read facts then do not
	// run.
	Facts Facts
}

// Failure is a rule that the delivered config does not meet, with the refusal and what the change
// needs instead. The refusal of a field's rule has the document's Name and the field's Path. The
// refusal of a kind's rule has neither, so its message must say what it is about.
type Failure struct {
	refusals.Refusal
	Takes schema.Takes
	// Reason is the rule's reason, which the client gets with the refusal. It is zero if the rule
	// has none.
	Reason reason.Reason
}

// FactError is a fact that a rule reads but that could not be loaded. The delivery is then refused.
type FactError struct {
	Name string
	Err  error
}

func (e *FactError) Error() string {
	return fmt.Sprintf("cannot check: fact %s: %s", e.Name, bounded(e.Err.Error()))
}
func (e *FactError) Unwrap() error { return e.Err }

// Evaluate returns the rules that the config in does not meet, in the order of the set. If a rule
// cannot be evaluated or a fact cannot be loaded, it returns an error, and the delivery is refused.
func (s *Set) Evaluate(in Input) ([]Failure, error) {
	next, old := in.Documents.Documents(), in.Old.Documents()
	cfg, oldCfg := ConfigOf(in.Documents), ConfigOf(in.Old)
	node := nodeOf(in.Node, next)
	var failures []Failure
	for _, p := range s.Programs {
		if len(p.Facts) > 0 && in.Facts == nil {
			continue
		}
		if p.Path == nil {
			vars := map[string]any{
				"documents":    documentsOf(next, p),
				"oldDocuments": documentsOf(old, p),
			}
			f, err := p.evaluate(vars, cfg, oldCfg, node, in.Facts, "")
			if err != nil {
				return nil, err
			}
			failures = append(failures, f...)
			continue
		}
		for _, d := range kindDocuments(next, p) {
			self, ok := valueAt(d.Object, p.Path)
			if !ok {
				continue
			}
			oldSelf, hasOld := any(nil), false
			if o, ok := oldDocument(old, p, d.Name); ok {
				oldSelf, hasOld = valueAt(o.Object, p.Path)
			}
			if p.Transition && !hasOld {
				continue
			}
			vars := map[string]any{"self": self, "oldSelf": oldSelf}
			f, err := p.evaluate(vars, cfg, oldCfg, node, in.Facts, d.Name)
			if err != nil {
				return nil, err
			}
			failures = append(failures, f...)
		}
	}
	return failures, nil
}

// nodeOf returns the variable node. node.name is the node's name. node.addresses are the static
// addresses of docs that are IP addresses, as in the node certificate, so ip() accepts every one of
// them.
func nodeOf(name string, docs config.Documents) map[string]any {
	addresses := []any{}
	for _, a := range config.StaticAddresses(docs) {
		if addr, err := netip.ParseAddr(a); err == nil && addr.Zone() == "" {
			addresses = append(addresses, a)
		}
	}
	return map[string]any{"name": name, "addresses": addresses}
}

// bindFacts sets <ident>.<name> in vars for each of the names. The value is a function that loads
// the fact when evaluation first reads it. If facts is nil, every fact is null. factErr gets the
// first fact that cannot be loaded.
func bindFacts(vars map[string]any, ident string, names []string, facts Facts, factErr *error) {
	for _, name := range names {
		vars[ident+"."+name] = func() ref.Val {
			if facts == nil {
				return types.NullValue
			}
			v, err := facts.Fact(name)
			if err != nil {
				if *factErr == nil {
					*factErr = &FactError{Name: name, Err: err}
				}
				return types.NewErr("%v", err)
			}
			return adapter{}.NativeToValue(celValue(v))
		}
	}
}

// evalBool evaluates prg, the check of a rule, with vars. If bindFacts stored an error in factErr,
// that error is returned, whatever the result of the rule. If the rule gives no bool, the error
// says why. rule describes the rule in this error. If a key is missing, it is named only if it is
// one of fields.
func evalBool(prg cel.Program, vars map[string]any, rule string, fields []string, factErr *error) (bool, error) {
	out, _, err := prg.Eval(vars)
	if *factErr != nil {
		return false, *factErr
	}
	if err != nil {
		return false, errors.New(cannotEvaluate(rule, err, fields))
	}
	ok, isBool := out.(types.Bool)
	if !isBool {
		return false, fmt.Errorf("%s yields %s, not a bool", rule, out.Type().TypeName())
	}
	return bool(ok), nil
}

// evaluate runs the program with the given variables. doc is the name of the document if the rule
// belongs to a field, and empty otherwise.
func (p *Program) evaluate(vars map[string]any, cfg, oldCfg, node map[string]any, facts Facts, doc string) ([]Failure, error) {
	vars["config"], vars["oldConfig"], vars["node"] = cfg, oldCfg, node
	vars[documentConfig] = cfg
	var factErr error
	bindFacts(vars, "facts", p.Facts, facts, &factErr)
	where := p.Where()
	if doc != "" {
		where = refusals.Refusal{Kind: p.Kind.Kind, Name: doc, Path: strings.Join(p.Path, ".")}.Where()
	}
	ok, err := evalBool(p.check, vars, p.named(), p.checkFields, &factErr)
	// Return a fact error unchanged, without "cannot check".
	if factErr != nil {
		return nil, factErr
	}
	if err != nil {
		return nil, fmt.Errorf("cannot check: %s: %w", where, err)
	}
	if ok {
		return nil, nil
	}
	f := Failure{Refusal: refusals.Refusal{Kind: p.Kind.Kind, Message: p.Rule.Message}, Takes: p.Takes, Reason: ruleReason(p.Reason, p.Kind.APIVersion)}
	if doc != "" {
		f.Name, f.Path = doc, strings.Join(p.Path, ".")
	}
	if p.message != nil {
		msg, _, err := p.message.Eval(vars)
		if factErr != nil {
			return nil, factErr
		}
		if s, isString := msg.(types.String); err == nil && isString {
			f.Message = refusals.Printable(string(s))
		} else if f.Message == "" {
			f.Message = "the config does not meet " + p.named() + " of " + p.Where() + ", whose messageExpression fails"
			if why := messageError(msg, err, p.messageFields); why != "" {
				f.Message += ": " + why
			}
		}
	}
	if f.Message == "" {
		f.Message = "the config does not meet " + p.named() + " of " + p.Where()
	}
	return []Failure{f}, nil
}

// messageError explains why a messageExpression gave no string. That is the kind of its error err,
// or the type of its result msg.
func messageError(msg ref.Val, err error, fields []string) string {
	if err != nil {
		return evalError(err, fields)
	}
	if msg == nil {
		return ""
	}
	return fmt.Sprintf("it yields %s, not a string", msg.Type().TypeName())
}

// FactInput returns what command facts read when next is checked against old. Both have the form
// that rules see, as config and oldConfig.
func FactInput(next, old config.Redacted) map[string]any {
	return map[string]any{"config": ConfigOf(next), "oldConfig": ConfigOf(old)}
}

// ConfigOf returns a config set in the form that rules and command facts read. Objects are keyed by
// apiVersion, kind and name, and their secret values are hidden.
func ConfigOf(docs config.Redacted) map[string]any {
	out := map[string]any{}
	for _, d := range docs.Documents() {
		kinds, ok := out[d.APIVersion].(map[string]any)
		if !ok {
			kinds = map[string]any{}
			out[d.APIVersion] = kinds
		}
		names, ok := kinds[d.Kind].(map[string]any)
		if !ok {
			names = map[string]any{}
			kinds[d.Kind] = names
		}
		names[d.Name] = celValue(d.Object)
	}
	return out
}

// documentsOf returns the documents of the program's kind by name.
func documentsOf(docs []config.Document, p *Program) map[string]any {
	out := map[string]any{}
	for _, d := range kindDocuments(docs, p) {
		out[d.Name] = celValue(d.Object)
	}
	return out
}

func kindDocuments(docs []config.Document, p *Program) []config.Document {
	var out []config.Document
	for _, d := range docs {
		if d.APIVersion == p.Kind.APIVersion && d.Kind == p.Kind.Kind {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b config.Document) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// oldDocument returns the document of the running config that a field's rule compares with. It is
// the one with the same name. If a node can have only one document of the kind, the name does not
// matter, so that renaming the document does not bypass the rule.
func oldDocument(old []config.Document, p *Program, name string) (config.Document, bool) {
	docs := kindDocuments(old, p)
	if !p.Kind.Multiple {
		if len(docs) == 1 {
			return docs[0], true
		}
		return config.Document{}, false
	}
	for _, d := range docs {
		if d.Name == name {
			return d, true
		}
	}
	return config.Document{}, false
}

// valueAt returns the value at path in obj, and false if there is none.
func valueAt(obj map[string]any, path []string) (any, bool) {
	var v any = obj
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[key]; !ok {
			return nil, false
		}
	}
	return celValue(v), true
}

// celValue converts JSON from documents and facts for CEL. A number becomes an int if it is whole,
// and a double otherwise, because CEL compares ints only with ints.
func celValue(v any) any { return schema.MapJSON(v, celLeaf) }

// celLeaf converts a value for celValue that is neither an object nor an array.
func celLeaf(v any) any {
	switch v := v.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		f, _ := v.Float64()
		return f
	case float64:
		if v == float64(int64(v)) {
			return int64(v)
		}
		return v
	}
	return v
}

// Refusal returns the message for the failures of a config's rules. It starts with the strongest
// consequence: a refusal, then a reinstall of the node, then chalkctl storage reset. The message of
// each rule follows and says what the change is and what to do.
func Refusal(failures []Failure, node string) string {
	takes := func(t schema.Takes) bool {
		return slices.ContainsFunc(failures, func(f Failure) bool { return f.Takes == t })
	}
	head := "the config takes chalkctl storage reset"
	switch {
	case takes(schema.Refuse):
		head = "the config is refused"
	case takes(schema.Reinstall):
		head = "the config takes a reinstall of " + node
	}
	return head + ": " + strs.Join(failures, "; ")
}

// maxErrorText limits the length in bytes of a fact's loading error in a refusal.
const maxErrorText = 512

// evalErrors maps the start of a CEL evaluation error to the text shown in a refusal. CEL's errors
// contain the value they are about, and a rule may have read that value from a secret or a fact. A
// refusal therefore shows only the kind of error, and nothing for an error not listed here.
var evalErrors = []struct{ prefix, says string }{
	{"no such key: ", "no such key"},
	{"index out of bounds: ", "index out of bounds"},
	{"index out of range: ", "index out of bounds"},
	{"no such overload", "no such overload"},
	{"unknown time zone ", "unknown time zone"},
	{"operation cancelled: actual cost limit exceeded", "the image's rule is too costly for this config"},
	{"integer overflow", "overflow"},
	{"unsigned integer overflow", "overflow"},
	{"duration overflow", "overflow"},
	{"timestamp overflow", "overflow"},
	{"division by zero", "division by zero"},
	{"modulus by zero", "division by zero"},
	{"type conversion error", "conversion error"},
	{"invalid RFC 3339 timestamp", "conversion error"},
	{"a cidr does not convert", "conversion error"},
	{"an ip does not convert", "conversion error"},
}

// invalidInput matches the error of an extension function that got an unsuitable argument: "join:
// invalid input: <value>". An example is join with a list that contains something other than
// strings.
var invalidInput = regexp.MustCompile(`^[A-Za-z.]+: invalid input: `)

// libraryErrors are the errors of chalkos's own functions. They contain no values and can be shown.
var libraryErrors = []string{errNotCIDR, errNotIP, errNotSize, errNegativeIndex, errPastRange, errNotPortRange}

// evalError returns the text for a refusal if a rule or a messageExpression fails with err. It is
// the kind of error, or empty if evalErrors does not list it. A missing key is named only if it is
// in fields, the schema fields the expression reads. Such a name comes from the schema and not from
// a value.
func evalError(err error, fields []string) string {
	text := err.Error()
	if slices.Contains(libraryErrors, text) {
		return text
	}
	if key, ok := strings.CutPrefix(text, "no such key: "); ok && slices.Contains(fields, key) {
		return "no such key: " + key + ", a field the config leaves out; test it with has() first"
	}
	for _, e := range evalErrors {
		if strings.HasPrefix(text, e.prefix) {
			return e.says
		}
	}
	if invalidInput.MatchString(text) {
		return "invalid input to a function"
	}
	return ""
}

// cannotEvaluate returns the error text for a rule that cannot be evaluated because of err. rule
// describes the rule.
func cannotEvaluate(rule string, err error, fields []string) string {
	if says := evalError(err, fields); says != "" {
		return rule + " cannot be evaluated: " + says
	}
	return rule + " cannot be evaluated"
}

// namedLength is the maximum number of runes that named quotes from a rule.
const namedLength = 80

// named describes the rule in errors and default refusals. It uses the rule's description. Without
// one it uses the text of the rule, with white space collapsed and cut to namedLength runes. Both
// come from the image, not from the config.
func (p *Program) named() string {
	text := p.Description
	if text == "" {
		text = strings.Join(strings.Fields(p.Rule.Rule), " ")
		if r := []rune(text); len(r) > namedLength {
			text = string(r[:namedLength-1]) + "…"
		}
	}
	return fmt.Sprintf("the rule %q", text)
}

// bounded returns s cut to at most maxErrorText bytes, without splitting a character.
func bounded(s string) string {
	if len(s) <= maxErrorText {
		return s
	}
	cut := maxErrorText
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// ruleReason returns the reason of a rule. A bare NAME gets the API group of the rule's kind, taken
// from apiVersion. An empty name means no reason. The schema already refused malformed names and
// reasons in chalkos.dev when the image was built.
func ruleReason(name, apiVersion string) reason.Reason {
	if name == "" {
		return reason.Reason{}
	}
	r, err := reason.ParseRule(name)
	if err != nil {
		return reason.Reason{}
	}
	if r.Domain == "" {
		r.Domain, _, _ = strings.Cut(apiVersion, "/")
	}
	return r
}

// Applies reports whether the rule applies to the documents. A field's rule needs a document with
// that field. A kind's rule always applies, even without documents of its kind.
func (p *Program) Applies(next config.Documents) bool {
	if p.Path == nil {
		return true
	}
	for _, d := range kindDocuments(next, p) {
		if _, ok := valueAt(d.Object, p.Path); ok {
			return true
		}
	}
	return false
}
