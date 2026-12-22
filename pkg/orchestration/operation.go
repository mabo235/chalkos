package orchestration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"github.com/santhosh-tekuri/jsonschema/v6"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// Commands has the names of the flavor's chalkctl command. The first is the canonical name, and the
// others are aliases.
type Commands struct {
	Names []string `json:"names"`
}

// Operation is a command of the flavor. Args is a JSON Schema object whose properties become
// --<name> flags. Steps run in order. CLI marks an operation that only chalkctl can run.
type Operation struct {
	Help string          `json:"help"`
	Args json.RawMessage `json:"args,omitempty"`
	CLI  bool            `json:"cli,omitempty"`
	// DerivesFrom lists the managed materials that the operation's outputs are made from. That is
	// an x509-ca it issues from or whose certificates it renders, or a signing key whose public key
	// it renders. After a rotation of one of them the outputs are stale, and a caller that keeps
	// them runs the operation again. An operation with DerivesFrom must not call a hook that
	// writes.
	DerivesFrom []string `json:"derivesFrom,omitempty"`
	Steps       []OpStep `json:"steps"`
}

// OpStep is a hook call (Hook, On, Args) or an engine primitive (Engine with Issue or Render).
// Later steps read its result as steps.<name>, and the operation's trail shows the same name. An
// empty Name means the name of the hook or primitive. Output says which part of the result the
// operation returns.
type OpStep struct {
	Name   string            `json:"name,omitempty"`
	Hook   string            `json:"hook,omitempty"`
	On     On                `json:"on,omitzero"`
	Args   map[string]string `json:"args,omitempty"`
	Engine string            `json:"engine,omitempty"`
	Issue  *Issue            `json:"issue,omitempty"`
	Render *Render           `json:"render,omitempty"`
	Output *Output           `json:"output,omitempty"`
}

// Key returns the step's name, or the name of its hook or engine primitive if it has none.
func (s OpStep) Key() string {
	switch {
	case s.Name != "":
		return s.Name
	case s.Hook != "":
		return s.Hook
	}
	return s.Engine
}

// The engine primitives that an operation's step can use.
const (
	EngineIssue  = "issue"
	EngineRender = "render"
)

// Issue issues a leaf certificate from From, a managed x509-ca material of the cluster. Usages are
// "client" and "server". Validity and the fields of Subject are CEL. They give strings, except the
// organizations, which are a list of strings.
type Issue struct {
	From     string       `json:"from"`
	Usages   []string     `json:"usages"`
	Subject  IssueSubject `json:"subject"`
	Validity string       `json:"validity"`
}

// IssueSubject is the subject of an issued leaf. Both fields are CEL.
type IssueSubject struct {
	CommonName    string `json:"commonName"`
	Organizations string `json:"organizations,omitempty"`
}

// RenderFuncs are the functions available in a render step's template, besides those of
// text/template. base64 encodes a value's text as standard base64. A kubeconfig needs this for the
// PEM in certificate-authority-data, client-certificate-data and client-key-data.
var RenderFuncs = template.FuncMap{
	"base64": func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) },
}

// Render is a Go text/template in the descriptor. Its Values are CEL.
type Render struct {
	Template string            `json:"template"`
	Values   map[string]string `json:"values,omitempty"`
}

// Output is a step result that the operation returns under Name: a credential, a table, text or
// JSON. It is written to File if set, and otherwise to standard output.
type Output struct {
	Name string      `json:"name"`
	Type string      `json:"type"`
	File *OutputFile `json:"file,omitempty"`
}

// The types of an operation's output.
const (
	OutputCredential = "credential"
	OutputTable      = "table"
	OutputText       = "text"
	OutputJSON       = "json"
)

// OutputFile is the file of an output. Default is the path used without --<output>. Mode is octal,
// such as "0600".
type OutputFile struct {
	Default string `json:"default"`
	Mode    string `json:"mode"`
}

// FileMode returns the mode of the output's file. Without an explicit Mode it is 0600 for a
// credential and 0644 for any other output.
func (o Output) FileMode() (uint32, error) {
	mode := ""
	if o.File != nil {
		mode = o.File.Mode
	}
	switch {
	case mode != "":
	case o.Type == OutputCredential:
		return 0o600, nil
	default:
		return 0o644, nil
	}
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil || m > 0o777 {
		return 0, fmt.Errorf("mode %q is no file mode in octal, such as 0600", mode)
	}
	return uint32(m), nil
}

// CoreCommands are chalkctl's own commands. A flavor command must not use these names. chalkctl's
// tests check that the list matches its command tree.
var CoreCommands = []string{"apply", "client", "cluster", "completion", "config", "context", "disks", "gen",
	"help", "install", "logs", "node", "recovery-key", "rotate", "run", "runs", "secrets",
	"secureboot", "status", "storage", "upgrade", "validate", "version"}

// ReservedFlags are the flags that chalkctl gives every operation's command, besides one flag per
// output. No argument or output may use these names. chalkctl's tests check that the list is up to
// date.
var ReservedFlags = []string{"address", "client", "cluster", "context", "file", "help", "identity",
	"overwrite", "runs-dir", "secrets", "take-over", "timeout"}

// word matches the name of a command or an operation.
var word = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// identifier matches the name of an argument or an output. CEL reads an argument as args.<name>,
// and FlagName turns the name into a chalkctl flag.
var identifier = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)

// FlagName returns the flag of an argument or an output: the name in kebab case. maxMoves becomes
// max-moves.
func FlagName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// argTypes are the JSON Schema types allowed for an operation's argument. An array must be of
// strings, and a duration is a string.
var argTypes = []string{"array", "boolean", "integer", "string"}

// operations checks the descriptor's commands and operations against its hooks and against d, the
// image's declarations of materials. d is nil for an image without materials.
func (c *checks) operations(desc *Descriptor, d *materials.Declarations) {
	if desc.Commands != nil {
		for i, name := range desc.Commands.Names {
			at := fmt.Sprintf("commands.names[%d]", i)
			switch {
			case slices.Contains(CoreCommands, name):
				c.add(at, "%q is a chalkctl command; name the flavor's commands otherwise", name)
			case !word.MatchString(name):
				c.add(at, "%q is no lower-case word, such as acmedb or adb", name)
			case slices.Index(desc.Commands.Names, name) < i:
				c.add(at, "%q is named twice", name)
			}
		}
	}
	if len(desc.Operations) > 0 && (desc.Commands == nil || len(desc.Commands.Names) == 0) {
		c.add("operations", "operations need commands.names, the chalkctl command they run under")
	}
	for _, name := range slices.Sorted(maps.Keys(desc.Operations)) {
		c.operation(name, desc.Operations[name], d)
	}
}

func (c *checks) operation(name string, op Operation, d *materials.Declarations) {
	at := "operations." + name
	if !word.MatchString(name) {
		c.add(at, "%q is no lower-case word, such as rebalance", name)
	}
	if op.Help == "" {
		c.add(at+".help", "an operation says what it does")
	}
	args, err := ArgNames(op)
	if err != nil {
		c.add(at+".args", "%v", err)
	}
	for _, arg := range args {
		if slices.Contains(ReservedFlags, FlagName(arg)) {
			c.add(at+".args."+arg, "chalkctl gives every operation --%s; name the argument otherwise", FlagName(arg))
		}
	}
	for i, m := range op.DerivesFrom {
		if !derivable(d, m) {
			c.add(fmt.Sprintf("%s.derivesFrom[%d]", at, i), "%q is no x509-ca or signing-key material of the image", m)
		}
	}
	if len(op.DerivesFrom) > 0 {
		for _, s := range op.Steps {
			if s.Hook != "" && c.b.Writes(s.Hook) {
				c.add(at+".derivesFrom", "the operation calls %s, a hook that writes; an operation with derivesFrom is run again on its own and must only read", s.Hook)
			}
		}
	}
	if len(op.Steps) == 0 {
		c.add(at+".steps", "an operation has a step at least")
	}
	seen := map[string]bool{}
	outputs := map[string]bool{}
	var issued []string
	for i, s := range op.Steps {
		sat := fmt.Sprintf("%s.steps[%d]", at, i)
		if key := s.Key(); key != "" && seen[key] {
			c.add(sat, "an earlier step is called %s; name this one otherwise", key)
		} else {
			seen[key] = true
		}
		c.opStep(sat, s, d)
		if s.Issue != nil && !slices.Contains(op.DerivesFrom, s.Issue.From) {
			c.add(sat+".issue.from", "%q is not in derivesFrom", s.Issue.From)
		}
		if o := s.Output; o != nil {
			c.output(sat+".output", *o, args, outputs)
			if from := credentialFrom(s, issued); from != "" && o.Type != OutputCredential {
				c.add(sat+".output.type", "%q; it is credential, as the step gives %s", o.Type, from)
			}
		}
		// A render that reads a credential is a credential too, even if it is not an output.
		if credentialFrom(s, issued) != "" {
			issued = append(issued, s.Key())
		}
	}
}

// credentialFrom explains why the step's value is a credential, or returns "" if it is not. It is
// one if the step issues a leaf, or if its render values read one of the earlier steps in issued.
func credentialFrom(s OpStep, issued []string) string {
	switch {
	case s.Engine == EngineIssue:
		return "the leaf it issues"
	case s.Engine == EngineRender && s.Render != nil:
		for _, name := range slices.Sorted(maps.Keys(s.Render.Values)) {
			for _, read := range stepsRead(s.Render.Values[name]) {
				if slices.Contains(issued, read) {
					return "the credential of step " + read
				}
			}
		}
	}
	return ""
}

// stepsRead returns the steps an expression reads as steps.<name>. It returns nil if the expression
// does not parse.
func stepsRead(expr string) []string {
	parser, err := cel.NewEnv()
	if err != nil {
		return nil
	}
	a, iss := parser.Parse(expr)
	if iss.Err() != nil {
		return nil
	}
	var reads []string
	celast.PreOrderVisit(a.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if field, in, ok := fieldOf(e); ok && in.Kind() == celast.IdentKind && in.AsIdent() == "steps" {
			reads = append(reads, field)
		}
	}))
	return reads
}

func (c *checks) opStep(at string, s OpStep, d *materials.Declarations) {
	switch {
	case s.Hook != "" && s.Engine != "":
		c.add(at, "a step calls a hook or the engine, not both")
		return
	case s.Hook == "" && s.Engine == "":
		c.add(at, "a step calls a hook or the engine (issue or render)")
		return
	case s.Hook != "":
		schema := c.hook(at, s.Hook)
		c.step(at, Step{Hook: s.Hook, Args: s.Args}, schema)
		switch {
		case s.On.Target:
			c.add(at+".on", "an operation has no target; use on.anyOf or on.each")
		case s.On.IsZero():
			c.add(at+".on", "a step of hook %s runs on.anyOf or on.each", s.Hook)
		}
		if s.Issue != nil || s.Render != nil {
			c.add(at, "a hook step takes neither issue nor render")
		}
		return
	}
	if !s.On.IsZero() || len(s.Args) > 0 {
		c.add(at, "an engine step runs in chalkctl; it takes neither on nor args")
	}
	switch s.Engine {
	case EngineIssue:
		if s.Issue == nil || s.Render != nil {
			c.add(at, "an issue step gives issue alone")
			return
		}
		c.issue(at+".issue", *s.Issue, d)
	case EngineRender:
		if s.Render == nil || s.Issue != nil {
			c.add(at, "a render step gives render alone")
			return
		}
		if _, err := template.New("render").Funcs(RenderFuncs).Option("missingkey=zero").Parse(s.Render.Template); err != nil {
			c.add(at+".render.template", "%v", err)
		}
	default:
		c.add(at+".engine", "%q; it is issue or render", s.Engine)
	}
}

func (c *checks) issue(at string, is Issue, d *materials.Declarations) {
	var m materials.Material
	var ok bool
	if d != nil {
		m, ok = d.Materials[is.From]
	}
	if !ok || m.Type != materials.X509CA {
		c.add(at+".from", "%s is no x509-ca material of the image's secrets.json", is.From)
	}
	if len(is.Usages) == 0 {
		c.add(at+".usages", "a leaf is for client or server use, or both")
	}
	for i, u := range is.Usages {
		if u != "client" && u != "server" {
			c.add(fmt.Sprintf("%s.usages[%d]", at, i), "%q; it is client or server", u)
		}
	}
}

// derivable reports whether name is an x509-ca or signing-key material in the declarations d. An
// operation's outputs can only derive from these types.
func derivable(d *materials.Declarations, name string) bool {
	if d == nil {
		return false
	}
	m, ok := d.Materials[name]
	return ok && (m.Type == materials.X509CA || m.Type == materials.SigningKey)
}

func (c *checks) output(at string, o Output, args []string, seen map[string]bool) {
	flag := FlagName(o.Name)
	switch {
	case !identifier.MatchString(o.Name):
		c.add(at+".name", "%q is no name in camel case, such as kubeconfig or caBundle", o.Name)
	case seen[o.Name]:
		c.add(at+".name", "another output is called %s", o.Name)
	case slices.ContainsFunc(args, func(a string) bool { return FlagName(a) == flag }):
		c.add(at+".name", "%s names an argument too; the output's --%s would be both", o.Name, flag)
	case slices.Contains(ReservedFlags, flag):
		c.add(at+".name", "chalkctl gives every operation --%s; name the output otherwise", flag)
	}
	seen[o.Name] = true
	switch o.Type {
	case OutputCredential, OutputTable, OutputText, OutputJSON:
	default:
		c.add(at+".type", "%q; it is credential, table, text or json", o.Type)
	}
	if o.Type == OutputCredential && o.File == nil {
		c.add(at, "a credential is written to a file only; give it file")
	}
	if o.File != nil {
		if o.File.Default == "" {
			c.add(at+".file.default", "an output's file has a default path")
		}
		if _, err := o.FileMode(); err != nil {
			c.add(at+".file.mode", "%v", err)
		}
	}
}

// ArgNames returns the names of the operation's arguments, sorted. It fails if args is not a JSON
// Schema object with properties that chalkctl can turn into flags.
func ArgNames(op Operation) ([]string, error) {
	props, err := ArgSchemas(op)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(props)), nil
}

// ArgSchema has the parts of an argument's schema that chalkctl needs to make a flag.
type ArgSchema struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Default     any    `json:"default,omitempty"`
	Format      string `json:"format,omitempty"`
	Items       *struct {
		Type string `json:"type"`
	} `json:"items,omitempty"`
}

// ArgSchemas returns the operation's arguments by name.
func ArgSchemas(op Operation) (map[string]ArgSchema, error) {
	if len(op.Args) == 0 {
		return map[string]ArgSchema{}, nil
	}
	var s struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(op.Args, &s); err != nil {
		return nil, fmt.Errorf("args is no JSON Schema: %w", err)
	}
	if s.Type != "object" {
		return nil, fmt.Errorf("args is a JSON Schema of type object, not %q", s.Type)
	}
	out := map[string]ArgSchema{}
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
		var a ArgSchema
		if err := json.Unmarshal(s.Properties[name], &a); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		switch {
		case !identifier.MatchString(name):
			problems = append(problems, fmt.Sprintf("%q is no name in camel case, such as maxMoves", name))
		case !slices.Contains(argTypes, a.Type):
			problems = append(problems, fmt.Sprintf("%s is of type %q; an argument is a string, boolean, integer or array of strings", name, a.Type))
		case a.Type == "array" && (a.Items == nil || a.Items.Type != "string"):
			problems = append(problems, fmt.Sprintf("%s is an array of other items than strings", name))
		}
		out[name] = a
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return out, nil
}

// laterSteps adds a problem for each steps.<name> in the expression that is not an earlier step of
// the operation.
func (c *checks) laterSteps(x expression, a *celast.AST) {
	// steps may only be read by a literal name. Otherwise the check cannot tell which steps are
	// read.
	named := map[int64]bool{}
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if _, in, ok := fieldOf(e); ok && in.Kind() == celast.IdentKind && in.AsIdent() == "steps" {
			named[in.ID()] = true
		}
	}))
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() == celast.IdentKind && e.AsIdent() == "steps" && !named[e.ID()] {
			c.add(x.path, "steps is read by a step's name alone, as steps.<name>")
		}
	}))
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		field, in, ok := fieldOf(e)
		if !ok || in.Kind() != celast.IdentKind || in.AsIdent() != "steps" {
			return
		}
		switch {
		case slices.Contains(x.earlier, field):
		case slices.Contains(x.later, field):
			c.add(x.path, "steps.%s is a later step", field)
		default:
			c.add(x.path, "no step %s in the operation", field)
		}
	}))
}

// materialsRead adds a problem for each materials.<name> in the operation expression x that derives
// does not list. It also refuses reading materials without a literal name, because the check cannot
// tell which material that is.
func (c *checks) materialsRead(x expression, derives []string, a *celast.AST) {
	named := map[int64]bool{}
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		field, in, ok := fieldOf(e)
		if !ok || in.Kind() != celast.IdentKind || in.AsIdent() != "materials" {
			return
		}
		named[in.ID()] = true
		if !slices.Contains(derives, field) {
			c.add(x.path, "reads materials.%s, which derivesFrom does not list", field)
		}
	}))
	celast.PreOrderVisit(a.Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		if e.Kind() == celast.IdentKind && e.AsIdent() == "materials" && !named[e.ID()] {
			c.add(x.path, "materials is read by a material's name alone, as materials.<name>")
		}
	}))
}

// operationExpressions returns the expressions of the descriptor's operations, sorted by operation.
func operationExpressions(d *Descriptor) []expression {
	var xs []expression
	for _, name := range slices.Sorted(maps.Keys(d.Operations)) {
		op := d.Operations[name]
		var keys []string
		for _, s := range op.Steps {
			keys = append(keys, s.Key())
		}
		for i, s := range op.Steps {
			at := fmt.Sprintf("operations.%s.steps[%d]", name, i)
			x := func(path, expr string, place Place, want *types.Type) expression {
				return expression{path: at + path, expr: expr, place: place, want: want, op: name, earlier: keys[:i], later: keys[i:]}
			}
			if s.On.AnyOf != "" {
				xs = append(xs, x(".on.anyOf", s.On.AnyOf, PlaceOperationNode, types.BoolType))
			}
			if s.On.Each != "" {
				xs = append(xs, x(".on.each", s.On.Each, PlaceOperationNode, types.BoolType))
			}
			for _, arg := range slices.Sorted(maps.Keys(s.Args)) {
				e := x(".args."+arg, s.Args[arg], PlaceOperation, nil)
				e.hook, e.arg = s.Hook, arg
				xs = append(xs, e)
			}
			if is := s.Issue; is != nil {
				xs = append(xs, x(".issue.subject.commonName", is.Subject.CommonName, PlaceOperation, types.StringType))
				if is.Subject.Organizations != "" {
					xs = append(xs, x(".issue.subject.organizations", is.Subject.Organizations, PlaceOperation, types.NewListType(types.StringType)))
				}
				xs = append(xs, x(".issue.validity", is.Validity, PlaceOperation, types.StringType))
			}
			if r := s.Render; r != nil {
				for _, v := range slices.Sorted(maps.Keys(r.Values)) {
					xs = append(xs, x(".render.values."+v, r.Values[v], PlaceOperation, nil))
				}
			}
		}
	}
	return xs
}

// The object types of operations.
const (
	typeMaterial   = "chalkos.orchestration.Material"
	typeOpConfig   = "chalkos.orchestration.OperationConfig"
	typeOpCluster  = "chalkos.orchestration.OperationCluster"
	typeOpEndpoint = "chalkos.orchestration.Endpoint"
)

// operationVars sets the variables that operations can read. args is missing here because its type
// depends on the operation (see argsType).
func (e *envs) operationVars(obj func(string, map[string]*types.Type) *types.Type) {
	material := obj(typeMaterial, map[string]*types.Type{"cert": types.StringType, "trust": types.StringType, "publicKey": types.StringType})
	e.vars["steps"] = types.NewMapType(types.StringType, types.DynType)
	e.vars["materials"] = types.NewMapType(types.StringType, material)
	e.vars["config:operation"] = obj(typeOpConfig, map[string]*types.Type{"documents": types.DynType})
	e.vars["cluster:operation"] = obj(typeOpCluster, map[string]*types.Type{"name": types.StringType})
	e.vars["endpoints"] = types.NewMapType(types.StringType, obj(typeOpEndpoint, map[string]*types.Type{
		"host": types.StringType, "addresses": types.NewListType(types.StringType),
		"ports": types.NewListType(types.DynType), "urls": types.NewMapType(types.StringType, types.StringType),
	}))
}

// argsType returns the CEL type of the operation's args. It is an object with the operation's
// arguments, typed from their schemas.
func (e *envs) argsType(b *Bundle, op string) (*types.Type, error) {
	if t, ok := e.args[op]; ok {
		return t, nil
	}
	o, ok := b.Descriptor.Operations[op]
	if !ok {
		return nil, fmt.Errorf("no operation %s", op)
	}
	// Without arguments, args has no fields, so reading args.<name> fails the check.
	raw := o.Args
	if len(raw) == 0 {
		raw = json.RawMessage(`{"type": "object", "properties": {}}`)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	// Reading an argument that is not in the properties must fail the check.
	if m, ok := doc.(map[string]any); ok {
		if _, given := m["additionalProperties"]; !given {
			m["additionalProperties"] = false
		}
	}
	comp := jsonschema.NewCompiler()
	if err := comp.AddResource("args.json", doc); err != nil {
		return nil, err
	}
	s, err := comp.Compile("args.json")
	if err != nil {
		return nil, err
	}
	at := e.provider.Of(s, []string{"args", op})
	e.args[op] = at
	return at, nil
}

// opEnv returns the environment of an operation's place.
func (e *envs) opEnv(b *Bundle, place Place, op string) (*cel.Env, error) {
	key := placeKey{place, op}
	if env, ok := e.byOp[key]; ok {
		return env, nil
	}
	args, err := e.argsType(b, op)
	if err != nil {
		return nil, err
	}
	opts := append(rules.BaseEnvOptions(), library(), cel.CustomTypeProvider(e.provider), cel.Variable("args", args))
	for _, v := range placeVars[place] {
		name, _, _ := strings.Cut(v, ":")
		opts = append(opts, cel.Variable(name, e.vars[v]))
	}
	env, err := cel.NewCustomEnv(opts...)
	if err != nil {
		return nil, err
	}
	e.byOp[key] = env
	return env, nil
}

// placeKey identifies the environment of a place in one operation. Each operation has its own args.
type placeKey struct {
	place Place
	op    string
}

// Writes reports whether the hook is a write hook in the bundle's table.
func (b *Bundle) Writes(hookName string) bool {
	if b.Hooks == nil {
		return false
	}
	_, s, ok := b.Hooks.Hook(hookName)
	return ok && s.GetEffect() == hookv1.HookSchema_EFFECT_WRITE
}
