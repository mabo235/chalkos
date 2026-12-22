// Package operation runs a flavor's operations. The steps of an operation call hooks on nodes
// selected by CEL, issue leaves from the cluster's managed CAs, render templates and write outputs.
// The caller needs the secrets file, or only a client file for an operation that issues nothing.
package operation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
)

// Request describes one run of an operation.
type Request struct {
	Bundle *orchestration.Bundle
	// Name is the operation's name. Args are its arguments by name. Missing ones take their
	// defaults.
	Name string
	Args map[string]any
	// Cluster is the cluster's name. Secrets is the secrets file that issue steps issue from. It
	// may be the zero value for an operation that issues nothing.
	Cluster string
	Secrets clustersecrets.Secrets
	// Documents are the desired documents of each node, by node name. The on expression of a hook
	// step selects nodes by the roles these documents declare. config.documents and endpoints come
	// from the first node by name.
	Documents map[string][]config.Document
	// Dial connects to a node. ctx carries the fence that a call to a write hook needs.
	Dial func(ctx context.Context, node string) (*client.Conn, error)
	// Sink receives the outputs. Files is the sink of chalkctl run.
	Sink Sink
	Now  func() time.Time
	// Log, when set, receives the lines of the trail as they are added.
	Log io.Writer
}

// Result describes what a run did. Credentials appear in the trail only as digests. Materials and
// Expires are set only when the run succeeded.
type Result struct {
	Trail []string
	// Materials are the versions of the operation's DerivesFrom materials at the start of the run.
	// Nil for an operation without DerivesFrom, and for a failed run.
	Materials []MaterialVersion
	// Expires is the earliest expiry of the certificates the run issued. Zero if it issued none or
	// failed.
	Expires time.Time
}

// Run runs the operation's steps in order and writes their outputs. When a hook answers RETRY, Run
// asks again after the delay, until ctx ends. A DENIED answer or a failed hook ends the run.
func Run(ctx context.Context, r Request) (*Result, error) {
	op, ok := r.Bundle.Descriptor.Operations[r.Name]
	if !ok {
		return nil, fmt.Errorf("the flavor %s has no operation %s", r.Bundle.Descriptor.Flavor, r.Name)
	}
	c, err := orchestration.Compile(r.Bundle)
	if err != nil {
		return nil, err
	}
	args, err := withDefaults(op, r.Args)
	if err != nil {
		return nil, err
	}
	var versions []MaterialVersion
	if len(op.DerivesFrom) > 0 {
		if versions, err = Versions(r.Secrets, op.DerivesFrom); err != nil {
			return nil, err
		}
	}
	id := make([]byte, 4)
	rand.Read(id)
	x := &run{Request: r, op: op, c: c, id: "op-" + hex.EncodeToString(id), steps: map[string]any{}, res: &Result{}}
	if x.Now == nil {
		x.Now = time.Now
	}
	x.vars = map[string]any{
		"args": args, "steps": x.steps, "cluster": map[string]any{"name": r.Cluster},
		"flags": orchestration.FlagDefaults(r.Bundle.Descriptor), "materials": materialVars(r.Secrets),
	}
	x.vars["config"], x.vars["endpoints"] = x.documentVars()
	for _, s := range op.Steps {
		// Once the operation's time is up, no further step starts.
		if err := ctx.Err(); err != nil {
			return x.res, fmt.Errorf("%s: %w", s.Key(), err)
		}
		var v stepValue
		var err error
		switch s.Engine {
		case orchestration.EngineIssue:
			v, err = x.issue(s)
		case orchestration.EngineRender:
			v, err = x.render(s)
		default:
			v, err = x.hook(ctx, s)
		}
		// If the time ran out during the step, the output is not written. Its text is still
		// printed, as for a failed step.
		if err == nil && s.Output != nil {
			err = ctx.Err()
		}
		if err != nil {
			if o := s.Output; v != nil && o != nil && o.Type == orchestration.OutputText {
				_, _ = x.Sink.Write(*o, textOf(v), true)
			}
			return x.res, fmt.Errorf("%s: %w", s.Key(), err)
		}
		x.steps[s.Key()] = v.vars()
		if s.Output != nil {
			if err := x.output(*s.Output, v); err != nil {
				return x.res, err
			}
		}
	}
	x.res.Materials, x.res.Expires = versions, x.expires
	return x.res, nil
}

// run is the state of one run of an operation.
type run struct {
	Request
	op    orchestration.Operation
	c     *orchestration.Compiled
	id    string
	vars  map[string]any
	steps map[string]any
	res   *Result
	// expires is the earliest expiry of the leaves the run issued.
	expires time.Time
}

// stepValue is the result of a step. vars returns what later steps read as steps.<name>. The other
// methods return the step's outputs.
type stepValue interface {
	vars() any
	// text returns the value for a text output, data the value for JSON and tables.
	text() string
	data() any
}

// trail adds a line to the trail and writes it to Log.
func (x *run) trail(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	x.res.Trail = append(x.res.Trail, line)
	if x.Log != nil {
		fmt.Fprintln(x.Log, line)
	}
}

// stepHook starts the trail lines of hook steps, as "issue" and "render" do for the engine's steps.
const stepHook = "hook"

// line formats a trail line: the word for the kind of step, what it did, and the result.
func line(word, what, result string) string {
	return strings.TrimRight(fmt.Sprintf("%-7s %-51s %s", word, what, result), " ")
}

// eval evaluates an expression in one of the operation's steps.
func (x *run) eval(expr string) (any, error) {
	return x.c.EvalOp(orchestration.PlaceOperation, x.Name, expr, x.vars)
}

// hookValue is the answer of a hook step. Later steps read its facts. Its message is its text
// output.
type hookValue struct {
	facts   map[string]any
	message string
	// columns are the column names for a table of the facts, in the order of the hook's fields. Nil
	// if the schema of the facts has no order.
	columns []string
}

func (h hookValue) vars() any    { return h.facts }
func (h hookValue) text() string { return h.message }
func (h hookValue) data() any    { return h.facts }

// hook calls the step's hook. With on.anyOf it calls one of the selected nodes, and moves on to the
// next if it cannot reach one. With on.each it calls every selected node, sorted by name, and the
// facts are grouped by node name.
func (x *run) hook(ctx context.Context, s orchestration.OpStep) (stepValue, error) {
	expr := s.On.AnyOf
	if expr == "" {
		expr = s.On.Each
	}
	nodes, err := x.matching(expr)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no node of cluster %s is one of %q", x.Cluster, expr)
	}
	args := map[string]any{}
	for name, e := range s.Args {
		if args[name], err = x.eval(e); err != nil {
			return nil, fmt.Errorf("the argument %s: %w", name, err)
		}
	}
	in, err := structpb.NewStruct(args)
	if err != nil {
		return nil, err
	}
	write := x.Bundle.Writes(s.Hook)
	if s.On.Each != "" {
		facts := map[string]any{}
		var messages []string
		for _, node := range nodes {
			a, err := x.callOn(ctx, s, node, in)
			if err != nil {
				// Return the messages of the nodes that already answered. If the text output goes
				// to standard output, the trail left them out, so they must still be printed.
				if len(messages) > 0 {
					return hookValue{facts: facts, message: strings.Join(messages, "\n")}, err
				}
				return nil, err
			}
			facts[node] = a.Facts
			messages = append(messages, node+": "+a.Message)
		}
		return hookValue{facts: facts, message: strings.Join(messages, "\n")}, nil
	}
	var last error
	for _, node := range nodes {
		a, err := x.callOn(ctx, s, node, in)
		if err == nil {
			return hookValue{facts: orEmpty(a.Facts), message: a.Message, columns: x.columns(s.Hook)}, nil
		}
		// Any answer from a node ends the step, even a refusal. An unreachable node may be skipped
		// for a read. For a write it may be skipped only if the call was never sent, since the node
		// may otherwise have run the hook.
		if answered(err) || write && !client.NotSent(err) || !write && client.FromNode(err) || ctx.Err() != nil {
			return nil, err
		}
		x.trail("%s", line(stepHook, fmt.Sprintf("%s on %s", s.Key(), node), "not reached: "+err.Error()))
		last = err
	}
	return nil, last
}

// answered reports whether err is the hook's own answer or failure. Other errors mean that the call
// did not get an answer from the hook.
func answered(err error) bool {
	_, denied := errors.AsType[*hookcall.Denied](err)
	_, failed := errors.AsType[*hookcall.Failed](err)
	return denied || failed
}

// callOn calls the step's hook on node. After a RETRY it waits for the delay and calls again, until
// ctx ends.
func (x *run) callOn(ctx context.Context, s orchestration.OpStep, node string, args *structpb.Struct) (*hookcall.Answer, error) {
	conn, err := x.Dial(ctx, node)
	if err != nil {
		return nil, client.Unsent(err)
	}
	defer conn.Close()
	what := fmt.Sprintf("%s on %s", s.Key(), node)
	// The message of a credential step is the credential itself, so it must never reach the trail.
	message := func(m string) string {
		if s.Output != nil && s.Output.Type == orchestration.OutputCredential {
			return "(credential, redacted)"
		}
		return m
	}
	// A text output on standard output already prints the messages, so the trail leaves them out.
	// The message of a RETRY is not part of the output and stays in the trail.
	answer := func(m string) string { return "OK  " + message(m) }
	if o := s.Output; o != nil && x.printed(*o) {
		answer = func(string) string { return "OK" }
	}
	for attempt := uint32(1); ; attempt++ {
		a, err := hookcall.Call(ctx, conn, hookcall.Request{
			Hook: s.Hook, Cluster: x.Cluster, Run: x.id, Step: x.Name + "/" + s.Key(), Target: node, Args: args, Attempt: attempt,
		})
		retry, ok := errors.AsType[*hookcall.Retry](err)
		switch {
		case err == nil:
			x.trail("%s", line(stepHook, what, answer(a.Message)))
			return a, nil
		case !ok:
			if answered(err) {
				x.trail("%s", line(stepHook, what, "FAILED"))
			}
			return nil, err
		}
		x.trail("%s", line(stepHook, what, fmt.Sprintf("RETRY in %s  %s", retry.After, message(retry.Message))))
		wait := retry.After
		if wait <= 0 {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ctx.Err(), retry)
		case <-time.After(wait):
		}
	}
}

// matching returns the names of the cluster's nodes for which the on expression expr is true,
// sorted. Each node is described by its desired documents and the roles they declare.
func (x *run) matching(expr string) ([]string, error) {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(x.Documents)) {
		node := orchestration.DeclaredNode(x.Bundle.Descriptor.Flavor, name, x.Documents[name])
		vars := maps.Clone(x.vars)
		vars["node"], vars["role"] = node, x.c.DeclaredRoles(node)
		ok, err := x.c.BoolOp(orchestration.PlaceOperationNode, x.Name, expr, vars)
		if err != nil {
			return nil, fmt.Errorf("%s: on %q: %w", name, expr, err)
		}
		if ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// documentVars returns the variables config and endpoints, both from the first node by name.
// config.documents has the documents by kind. A kind that appears once maps to its document, a kind
// that appears more often maps to its documents by name. endpoints has the Endpoint documents by
// name, with their URLs by port name.
func (x *run) documentVars() (map[string]any, map[string]any) {
	var docs []config.Document
	if names := slices.Sorted(maps.Keys(x.Documents)); len(names) > 0 {
		docs = x.Documents[names[0]]
	}
	byKind := map[string][]any{}
	for _, d := range orchestration.DocumentList(docs) {
		kind := d.(map[string]any)["kind"].(string)
		byKind[kind] = append(byKind[kind], d)
	}
	documents := map[string]any{}
	for kind, ds := range byKind {
		if len(ds) == 1 {
			documents[kind] = ds[0]
			continue
		}
		named := map[string]any{}
		for _, d := range ds {
			named[d.(map[string]any)["name"].(string)] = d
		}
		documents[kind] = named
	}
	endpoints := map[string]any{}
	for _, d := range config.Documents(docs).Of(config.CoreAPI, "Endpoint") {
		e, err := config.Documents(docs).Endpoint(d.Name)
		if err != nil {
			continue
		}
		addresses, ports, urls := []any{}, []any{}, map[string]any{}
		for _, a := range e.Addresses {
			addresses = append(addresses, a.String())
		}
		for _, p := range e.Ports {
			ports = append(ports, map[string]any{"name": p.Name, "port": int64(p.Port)})
			if u, err := e.URL(config.EndpointRef{Name: d.Name, Port: p.Name}); err == nil {
				urls[p.Name] = u
			}
		}
		endpoints[d.Name] = map[string]any{"host": e.Host, "addresses": addresses, "ports": ports, "urls": urls}
	}
	return map[string]any{"documents": documents}, endpoints
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// withDefaults returns the given arguments and adds the missing ones, with their default or else
// the zero value of their type. It refuses an argument the operation does not take.
func withDefaults(op orchestration.Operation, given map[string]any) (map[string]any, error) {
	schemas, err := orchestration.ArgSchemas(op)
	if err != nil {
		return nil, err
	}
	args := map[string]any{}
	for name, v := range given {
		if _, ok := schemas[name]; !ok {
			return nil, fmt.Errorf("the operation takes no argument %s", name)
		}
		args[name] = v
	}
	for name, s := range schemas {
		if _, ok := args[name]; ok {
			continue
		}
		switch {
		case s.Default != nil:
			args[name] = s.Default
		case s.Type == "string":
			args[name] = ""
		case s.Type == "boolean":
			args[name] = false
		case s.Type == "integer":
			args[name] = int64(0)
		case s.Type == "array":
			args[name] = []any{}
		}
	}
	return args, nil
}

// columns returns the column names for a table of the hook's facts, in the order of the hook's
// fields. They come from the schema of the facts. The rows are the items of a list, which is either
// the facts' only property or the facts themselves. The result is nil if the schema has no order.
func (x *run) columns(hookName string) []string {
	_, schema, ok := x.Bundle.Hooks.Hook(hookName)
	if !ok || schema.GetFacts() == nil {
		return nil
	}
	s := schema.GetFacts().AsMap()
	if props, _ := s["properties"].(map[string]any); len(props) == 1 {
		for _, p := range props {
			s, _ = p.(map[string]any)
		}
	}
	items, _ := s["items"].(map[string]any)
	order, _ := items[hook.OrderKeyword].([]any)
	var out []string
	for _, name := range order {
		if n, ok := name.(string); ok {
			out = append(out, n)
		}
	}
	return out
}
