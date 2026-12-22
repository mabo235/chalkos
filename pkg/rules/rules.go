package rules

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/cost"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// costLimit limits the cost of a rule. The build estimates the cost from the maximum sizes of
// lists, maps and strings in the kind's schema. It assumes sizeHint elements where the schema sets
// no maximum. Two nested loops over a kind's documents fit within the limit, but three do not. A
// node stops a rule that exceeds the same limit on its actual documents.
const (
	sizeHint  = 256
	costLimit = 10_000_000
)

// Program is a compiled rule of a kind or a field.
type Program struct {
	schema.Rule
	// Kind is the kind that declares the rule.
	Kind schema.Kind
	// Path is the field's path below the document, such as spec.ipFamilies. It is nil for a rule of
	// the kind.
	Path []string
	// Facts are the names of the facts the rule and its message read, sorted.
	Facts []string
	// Transition is true if a field's rule reads oldSelf. Such a rule runs only if the running
	// config has the field.
	Transition bool
	// ReadsHistory is true if the rule reads the config that is replaced. Offline checks may
	// evaluate such a rule with an empty old config.
	ReadsHistory bool

	check, message cel.Program
	// checkFields and messageFields are the schema fields that the rule and its message read (see
	// SchemaTypes.fieldsRead). An evaluation error may name these.
	checkFields, messageFields []string
}

// Where returns the kind or field that declares the rule, for messages.
func (p *Program) Where() string {
	if p.Path == nil {
		return p.Kind.Kind
	}
	return p.Kind.Kind + " " + strings.Join(p.Path, ".")
}

// Set is the compiled rules of an image's schemas, in the order of the kinds. For each kind its own
// rules come first, then those of its fields by path.
type Set struct {
	Programs []*Program
}

// Compile compiles all rules that the schemas in s declare. If s is nil, the set is empty. Rules on
// fields outside spec work too.
//
// A rule reads self at the path of its field. List items and map values have no fixed path, so a
// rule on or below one is refused. It must be on the list or the map itself.
//
// The error covers every rule that does not compile, with the kind or field that declares it.
func Compile(s *schema.Schemas) (*Set, error) {
	set := &Set{}
	if s == nil {
		return set, nil
	}
	var errs []error
	// Kind names are unique within an image, so document() needs only the name of the kind.
	apiVersions := map[string]string{}
	for _, k := range s.Kinds() {
		apiVersions[k.Kind] = k.APIVersion
	}
	for _, k := range s.Kinds() {
		kt, err := NewSchemaTypes(k.Kind)
		if err != nil {
			return nil, err
		}
		add := func(path []string, s *jsonschema.Schema, rules []schema.Rule) {
			for _, r := range rules {
				p, err := compile(apiVersions, kt, k, path, s, r)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				set.Programs = append(set.Programs, p)
			}
		}
		s.WalkSchema(k.APIVersion, k.Kind, func(n schema.Node) bool {
			a := n.Annotations()
			if len(n.Field) == 0 && len(a.KindRules) > 0 {
				add(nil, n.Schema, a.KindRules)
			}
			switch {
			case len(a.Rules) == 0:
			case len(n.Field) == 0:
				errs = append(errs, fmt.Errorf("%s: x-chalkos-rules at the schema's root; a kind declares its own rules in x-chalkos-kind", k.Kind))
			case slices.Contains(n.Field, schema.ItemStep) || slices.Contains(n.Field, schema.ValueStep):
				errs = append(errs, fmt.Errorf("%s %s: a rule below a list item or a map value has no path to bind self to; declare it on the list or the map", k.Kind, n.Path))
			default:
				add(slices.Clone(n.Field), n.Schema, a.Rules)
			}
			return true
		})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return set, nil
}

// compile compiles a rule of the kind k. path is the field the rule is on, or nil for a rule of the
// kind itself. s is the schema of the field or of the kind's documents. kt has the types of k's
// schema.
//
// Every rule can read config, oldConfig, node, document(kind, name) and facts.<name>. A field's
// rule can also read self and oldSelf. A kind's rule can also read documents and oldDocuments,
// which map names to documents.
func compile(apiVersions map[string]string, kt *SchemaTypes, k schema.Kind, path []string, s *jsonschema.Schema, r schema.Rule) (*Program, error) {
	p := &Program{Rule: r, Kind: k, Path: path}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: rule %q: %s", p.Where(), r.Rule, fmt.Sprintf(format, args...))
	}
	self := kt.Of(s, path)
	estimate := fieldEstimator(s)
	opts := []cel.EnvOption{documents(apiVersions), cel.CustomTypeProvider(kt), kt.indexes()}
	if path == nil {
		estimate = kindEstimator(s)
		docs := cel.MapType(cel.StringType, self)
		opts = append(opts, cel.Variable("documents", docs), cel.Variable("oldDocuments", docs))
	} else {
		opts = append(opts, cel.Variable("self", self), cel.Variable("oldSelf", self))
	}
	base, err := newEnv("config", "oldConfig")
	if err == nil {
		base, err = base.Extend(opts...)
	}
	if err != nil {
		return nil, err
	}
	e, parsed, facts, err := parseRule(base, []string{"facts"}, r.Rule, r.MessageExpression)
	if err != nil {
		return nil, fail("%v", err)
	}
	check, message := parsed[0], parsed[1]
	p.Facts = facts
	if p.check, p.checkFields, err = program(e, check, cel.BoolType, estimate); err != nil {
		return nil, fail("%v", err)
	}
	if message != nil {
		if p.message, p.messageFields, err = program(e, message, cel.StringType, estimate); err != nil {
			return nil, fail("messageExpression: %v", err)
		}
	}
	p.Transition = path != nil && reads(check, "oldSelf")
	p.ReadsHistory = p.Transition || reads(check, "oldConfig") || reads(check, "oldDocuments")
	return p, nil
}

// parseRule parses rule and the expressions in srcs. It returns base extended with a variable
// <ident>.<name> for every fact they read and every one of idents. It also returns the parsed
// expressions and the sorted names of the facts. rule must not be empty. An empty expression in
// srcs has a nil AST.
func parseRule(base *cel.Env, idents []string, rule string, srcs ...string) (*cel.Env, []*cel.Ast, []string, error) {
	if strings.TrimSpace(rule) == "" {
		return nil, nil, nil, errors.New("the rule is empty")
	}
	parsed := make([]*cel.Ast, 1+len(srcs))
	var facts []string
	for i, src := range append([]string{rule}, srcs...) {
		if src == "" {
			continue
		}
		a, iss := base.Parse(src)
		if iss.Err() != nil {
			return nil, nil, nil, iss.Err()
		}
		names, err := factNames(a, idents...)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, n := range names {
			if !slices.Contains(facts, n) {
				facts = append(facts, n)
			}
		}
		parsed[i] = a
	}
	slices.Sort(facts)
	opts := make([]cel.EnvOption, 0, len(idents)*len(facts))
	for _, n := range facts {
		for _, ident := range idents {
			opts = append(opts, cel.Variable(ident+"."+n, cel.DynType))
		}
	}
	e, err := base.Extend(opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	return e, parsed, facts, nil
}

// program type-checks a parsed expression, which must give want or dyn, and refuses it if its cost,
// estimated by est, is too high. In the environment of a schema's rule it also returns the schema
// fields the expression reads (see SchemaTypes.fieldsRead).
func program(e *cel.Env, parsed *cel.Ast, want *cel.Type, est estimator) (cel.Program, []string, error) {
	checked, iss := e.Check(parsed)
	if iss.Err() != nil {
		return nil, nil, iss.Err()
	}
	var fields []string
	if kt, ok := e.CELTypeProvider().(*SchemaTypes); ok {
		var err error
		if fields, err = kt.fieldsRead(checked); err != nil {
			return nil, nil, err
		}
	}
	if out := checked.OutputType(); !out.IsExactType(want) && !out.IsExactType(cel.DynType) {
		return nil, nil, fmt.Errorf("yields %s, not %s", out, want)
	}
	cost, err := e.EstimateCost(checked, est)
	if err != nil {
		return nil, nil, err
	}
	if cost.Max > costLimit {
		return nil, nil, fmt.Errorf("costs up to %d, more than the limit of %d, with %d elements in each list, map and string whose schema sets no maxItems, maxProperties or maxLength", cost.Max, costLimit, sizeHint)
	}
	prg, err := e.Program(checked, cel.CostLimit(costLimit))
	return prg, fields, err
}

// estimator estimates the size of the values a rule reads, based on the schema at their path. It
// uses a list's maxItems, a string's maxLength or an object's maxProperties. If the schema sets no
// maximum, or the path has no schema, the size is sizeHint.
//
// The keys and elements of lists and maps are estimated in the same way, down to sizeDepth levels,
// which is the deepest nesting in the kinds' documents. Without this, CEL would treat a container
// with elements of unknown size as unlimited.
type estimator struct {
	// roots are the schemas of the variables a rule reads: self and oldSelf for a field's rule,
	// documents and oldDocuments for a kind's rule. Without them every size is sizeHint.
	roots map[string]*jsonschema.Schema
}

const sizeDepth = 8

// kindEstimator returns the estimator for a rule of a kind. doc is the schema of the kind's
// documents.
func kindEstimator(doc *jsonschema.Schema) estimator {
	docs := &jsonschema.Schema{AdditionalProperties: doc}
	return estimator{roots: map[string]*jsonschema.Schema{"documents": docs, "oldDocuments": docs}}
}

// fieldEstimator returns the estimator for a rule of a field with the schema s.
func fieldEstimator(s *jsonschema.Schema) estimator {
	return estimator{roots: map[string]*jsonschema.Schema{"self": s, "oldSelf": s}}
}

func (e estimator) EstimateSize(n cost.AstNode) *cost.SizeEstimate {
	// Return a new estimate each time, because the checker keeps and changes the estimates it gets.
	path := n.Path()
	if len(path) == 0 {
		return sizeOf(nil, sizeDepth)
	}
	s := e.roots[path[0]]
	for _, step := range path[1:] {
		s = stepInto(s, step)
	}
	return sizeOf(s, sizeDepth)
}

func (estimator) EstimateCallCost(string, string, *cost.AstNode, []cost.AstNode) *cost.CallEstimate {
	return nil
}

// sizeOf returns the estimated size of a value with the schema s, and of its keys and elements down
// to depth levels. s is nil if the schema is unknown.
func sizeOf(s *jsonschema.Schema, depth int) *cost.SizeEstimate {
	s = valueSchema(s)
	size := &cost.SizeEstimate{Min: 0, Max: sizeHint}
	var elem *jsonschema.Schema
	if s != nil {
		size.Max = boundOf(s)
		elem = s.Items2020
		if extra, ok := s.AdditionalProperties.(*jsonschema.Schema); ok {
			elem = extra
		}
	}
	if depth > 0 {
		size.Key = sizeOf(nil, depth-1)
		size.Elem = sizeOf(elem, depth-1)
	}
	return size
}

// boundOf returns the maximum size of a value with the schema s: maxItems for a list, maxLength for
// a string, maxProperties for an object. If s allows several of these types, the largest maximum
// counts. The result is sizeHint if one of them has no maximum, or if s allows none of them.
func boundOf(s *jsonschema.Schema) uint64 {
	types := []string{"array", "string", "object"}
	if s.Types != nil {
		types = s.Types.ToStrings()
	}
	bounds := map[string]*int{"array": s.MaxItems, "string": s.MaxLength, "object": s.MaxProperties}
	most, sized := uint64(0), false
	for _, t := range types {
		bound, ok := bounds[t]
		if !ok {
			continue
		}
		sized = true
		if bound == nil {
			return sizeHint
		}
		most = max(most, uint64(max(*bound, 0)))
	}
	if !sized {
		return sizeHint
	}
	return most
}

// stepInto returns the schema one step below s in a CEL cost path, or nil if it is unknown. A step
// is a field's name, @items, @values, @indices or @keys. When CEL loops over a dyn value, it uses
// @keys for the items of a list.
func stepInto(s *jsonschema.Schema, step string) *jsonschema.Schema {
	s = valueSchema(s)
	if s == nil {
		return nil
	}
	extra, _ := s.AdditionalProperties.(*jsonschema.Schema)
	switch step {
	case "@items":
		return s.Items2020
	case "@values":
		return extra
	case "@keys":
		return s.Items2020
	case "@indices":
		return nil
	}
	if p, ok := s.Properties[step]; ok {
		return p
	}
	return extra
}

// valueSchema follows the $ref of s. If s is an anyOf of null and one other branch, as nullOr
// writes it, it returns that branch. For any other anyOf it returns nil.
func valueSchema(s *jsonschema.Schema) *jsonschema.Schema {
	if s == nil {
		return nil
	}
	s = schema.Resolve(s)
	if len(s.AnyOf) == 0 {
		return s
	}
	var branch *jsonschema.Schema
	for _, b := range s.AnyOf {
		r := schema.Resolve(b)
		if r.Types != nil && slices.Equal(r.Types.ToStrings(), []string{"null"}) {
			continue
		}
		if branch != nil {
			return nil
		}
		branch = r
	}
	return valueSchema(branch)
}

// factNames returns the facts that a parsed expression reads as <ident>.<name>, for each of idents,
// such as facts. A node loads exactly these facts, so an expression must read them by a fixed name.
// Any other use of facts is refused, such as facts["share"], has() or facts on its own.
func factNames(a *cel.Ast, idents ...string) ([]string, error) {
	var names []string
	selected := map[int64]bool{}
	var bad error
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() != celast.SelectKind {
			return
		}
		sel := e.AsSelect()
		op := sel.Operand()
		if op.Kind() != celast.IdentKind || !slices.Contains(idents, op.AsIdent()) {
			return
		}
		if sel.IsTestOnly() {
			bad = fmt.Errorf("has() does not apply to %s: a fact the node cannot find reads as null", op.AsIdent())
		}
		selected[op.ID()] = true
		if !slices.Contains(names, sel.FieldName()) {
			names = append(names, sel.FieldName())
		}
	}))
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() == celast.IdentKind && slices.Contains(idents, e.AsIdent()) && !selected[e.ID()] && bad == nil {
			bad = fmt.Errorf("%s are read by name, as %s.<name>", e.AsIdent(), e.AsIdent())
		}
	}))
	return names, bad
}

// reads reports whether a checked expression reads the variable called name.
func reads(a *cel.Ast, name string) bool {
	found := false
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() == celast.IdentKind && e.AsIdent() == name {
			found = true
		}
	}))
	return found
}

// Of returns the rules of the kinds of apiVersion, for example to check only a config's storage.
func (s *Set) Of(apiVersion string) *Set {
	out := &Set{}
	for _, p := range s.Programs {
		if p.Kind.APIVersion == apiVersion {
			out.Programs = append(out.Programs, p)
		}
	}
	return out
}
