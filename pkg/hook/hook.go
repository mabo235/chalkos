// Package hook helps to write hooks: the gates, actions, facts, health and plan hooks of a flavor's
// orchestration descriptor. A hook program built with Serve answers chalkd's ProgramRequests. A
// flavor plugin of chalkd returns the same Handlers, and chalkd runs them in its own process.
//
// The arguments and facts of a hook are Go structs. Describe derives their JSON Schema, so a hook's
// interface is only written once. The package only imports the generated hook API, protobuf and the
// standard library, so that chalkd and third-party programs can link it.
package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

// APIVersion is the version of the protocol. Every ProgramRequest contains it.
const APIVersion = "hook.chalkos.dev/v1"

// DefaultTimeout limits a call of a hook that does not set Timeout.
const DefaultTimeout = 30 * time.Second

// Call is the information that a hook gets about its call.
type Call struct {
	// ID identifies the call in the journal.
	ID                       string
	Hook, Cluster, Run, Step string
	// Target is the node that the call is about. It is empty for a cluster-wide hook. Self is the
	// node that the hook runs on.
	Target, Self string
	Attempt      uint32
	Staged       bool
	// Deadline is the time after which the answer is no longer needed.
	Deadline time.Time
	// Peer is the client that called the hook, as verified by chalkd. It is nil on the console and
	// for chalkd's own calls, such as those of the node health hooks.
	Peer *hookv1.Peer
	// Log writes to the call's log, which chalkd puts in the journal with the call's ID. If it is
	// nil, slog's default logger is used. A built-in hook must log through Log, because chalkd's
	// default logger does not belong to the call.
	Log *slog.Logger
}

// Result is a hook's answer, with facts of type F.
type Result[F any] struct {
	result     hookv1.RunResponse_Result
	retryAfter time.Duration
	message    string
	reason     string
	facts      *F
}

// OK returns the answer that the hook is done. Later steps can read its facts.
func OK[F any](facts F, format string, args ...any) Result[F] {
	return Result[F]{result: hookv1.RunResponse_RESULT_OK, message: fmt.Sprintf(format, args...), facts: &facts}
}

// Retry returns the answer that the hook is not done yet. The caller asks again after the delay
// after. It must be positive, otherwise the hook counts as failed.
func Retry[F any](after time.Duration, format string, args ...any) Result[F] {
	return Result[F]{result: hookv1.RunResponse_RESULT_RETRY, retryAfter: after, message: fmt.Sprintf(format, args...)}
}

// Denied returns the answer that the run must not proceed. reason is one that the hook declares
// with Reasons, either "NAME" in the flavor's domain or "domain/NAME".
func Denied[F any](reason, format string, args ...any) Result[F] {
	return Result[F]{result: hookv1.RunResponse_RESULT_DENIED, reason: reason, message: fmt.Sprintf(format, args...)}
}

// Option sets a part of a hook's schema.
type Option func(*hookv1.HookSchema)

// Timeout limits each call of the hook. The default is DefaultTimeout.
func Timeout(d time.Duration) Option {
	return func(s *hookv1.HookSchema) { s.Timeout = durationpb.New(d) }
}

// Reasons sets the reasons with which the hook may deny, as "NAME" or "domain/NAME".
func Reasons(reasons ...string) Option {
	return func(s *hookv1.HookSchema) { s.Reasons = append(s.Reasons, reasons...) }
}

// Handler is a hook: its schema and the function that runs it.
type Handler struct {
	schema *hookv1.HookSchema
	run    func(ctx context.Context, c Call, args *structpb.Struct) (*hookv1.RunResponse, error)
}

// Name returns the hook's name.
func (h Handler) Name() string { return h.schema.GetName() }

// Schema returns a copy of the hook's schema, as listed by Describe.
func (h Handler) Schema() *hookv1.HookSchema { return proto.CloneOf(h.schema) }

// Run runs the hook for the call with args. It decodes args into the type of the hook's arguments.
// It refuses unknown fields, fields of the wrong type, and nulls that the type does not allow. An
// error means that the hook failed and never that it denied. A program then exits non-zero, and
// chalkd answers HOOK_FAILED.
func (h Handler) Run(ctx context.Context, c Call, args *structpb.Struct) (*hookv1.RunResponse, error) {
	return h.run(ctx, c, args)
}

// Read returns a hook that only reads: a gate, facts, health or plan hook. Its calls have no fence,
// and its results are not cached.
func Read[A, F any](name string, fn func(ctx context.Context, c Call, a A) Result[F], opts ...Option) Handler {
	return handler(name, hookv1.HookSchema_EFFECT_READ, fn, opts)
}

// Write returns a hook that may change something, which is an action. Its calls have a fence.
// chalkd stores its final result per run and step, so a repeated call gets the stored result. The
// hook must check the current state before it acts, because chalkd may run it again if an answer
// was lost.
func Write[A, F any](name string, fn func(ctx context.Context, c Call, a A) Result[F], opts ...Option) Handler {
	return handler(name, hookv1.HookSchema_EFFECT_WRITE, fn, opts)
}

func handler[A, F any](name string, effect hookv1.HookSchema_Effect, fn func(context.Context, Call, A) Result[F], opts []Option) Handler {
	argsSchema, argCreds, err := schemaOf(reflect.TypeFor[A](), "/args")
	if err != nil {
		panic(fmt.Sprintf("hook %s: its arguments: %v", name, err))
	}
	factsSchema, factCreds, err := schemaOf(reflect.TypeFor[F](), "/facts")
	if err == nil && len(factCreds) > 0 {
		err = fmt.Errorf("%s is tagged credential, which only arguments may be", factCreds[0])
	}
	if err != nil {
		panic(fmt.Sprintf("hook %s: its facts: %v", name, err))
	}
	s := &hookv1.HookSchema{Name: name, Effect: effect, Args: mustStruct(argsSchema), Facts: mustStruct(factsSchema),
		Timeout: durationpb.New(DefaultTimeout), Credentials: argCreds}
	for _, o := range opts {
		o(s)
	}
	if err := checkSchema(s); err != nil {
		panic(fmt.Sprintf("hook %s: %v", name, err))
	}
	return Handler{schema: s, run: func(ctx context.Context, c Call, args *structpb.Struct) (*hookv1.RunResponse, error) {
		var a A
		// encoding/json decodes a null as the zero value, and the hook could not tell the
		// difference.
		if err := checkNulls(argsSchema, args.AsMap(), "/args"); err != nil {
			return nil, fmt.Errorf("hook %s: its arguments: %w", name, err)
		}
		if err := decode(args, &a); err != nil {
			return nil, fmt.Errorf("hook %s: its arguments: %w", name, err)
		}
		if c.Log == nil {
			c.Log = slog.Default()
		}
		r := fn(ctx, c, a)
		return r.response(s)
	}}
}

var (
	validName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	validReason = regexp.MustCompile(`^([a-z0-9]([a-z0-9.-]*[a-z0-9])?/)?[A-Z][A-Z0-9_]*$`)
)

// checkSchema checks the hook's name, reasons and timeout.
func checkSchema(s *hookv1.HookSchema) error {
	if !validName.MatchString(s.Name) {
		return fmt.Errorf("the name does not match %s", validName)
	}
	for _, r := range s.Reasons {
		if !validReason.MatchString(r) {
			return fmt.Errorf("the reason %q is neither NAME nor domain/NAME", r)
		}
	}
	if s.Timeout.AsDuration() <= 0 {
		return fmt.Errorf("the timeout %s is not positive", s.Timeout.AsDuration())
	}
	return nil
}

// response returns r as a RunResponse. s is the schema of the hook.
func (r Result[F]) response(s *hookv1.HookSchema) (*hookv1.RunResponse, error) {
	resp := &hookv1.RunResponse{Result: r.result, Message: r.message}
	switch r.result {
	case hookv1.RunResponse_RESULT_RETRY:
		if r.retryAfter <= 0 {
			return nil, fmt.Errorf("hook %s answered RETRY after %s; the delay must be positive", s.Name, r.retryAfter)
		}
		resp.RetryAfter = durationpb.New(r.retryAfter)
	case hookv1.RunResponse_RESULT_DENIED:
		if !slices.Contains(s.Reasons, r.reason) {
			return nil, fmt.Errorf("hook %s denied with %q, which it does not declare (it declares: %s)", s.Name, r.reason, strings.Join(s.Reasons, ", "))
		}
		domain, name, ok := strings.Cut(r.reason, "/")
		if !ok {
			domain, name = "", r.reason
		}
		resp.Reason = &nodev1.ReasonDetail{Domain: domain, Reason: name}
	case hookv1.RunResponse_RESULT_UNSPECIFIED:
		return nil, fmt.Errorf("hook %s gave no result; answer with hook.OK, hook.Retry or hook.Denied", s.Name)
	}
	if r.facts != nil {
		facts, err := toStruct(*r.facts, "/facts")
		if err != nil {
			return nil, fmt.Errorf("hook %s: its facts: %w", s.Name, err)
		}
		resp.Facts = facts
	}
	return resp, nil
}

// Describe returns the Description of the hooks, sorted by name, with copies of their schemas. It
// panics if two hooks have the same name, because that is a bug in the program.
func Describe(handlers ...Handler) *hookv1.Description {
	d := &hookv1.Description{ApiVersions: []string{APIVersion}}
	seen := map[string]bool{}
	for _, h := range handlers {
		if seen[h.Name()] {
			panic("two hooks are called " + h.Name())
		}
		seen[h.Name()] = true
		d.Hooks = append(d.Hooks, h.Schema())
	}
	slices.SortFunc(d.Hooks, func(a, b *hookv1.HookSchema) int { return strings.Compare(a.Name, b.Name) })
	return d
}

// decode decodes a Struct into v through JSON. It refuses fields that v does not have.
func decode(s *structpb.Struct, v any) error {
	data, err := s.MarshalJSON()
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// checkNulls returns an error for a null in v where the schema s does not allow one. at is the JSON
// pointer of v. Fields that are not in s are ignored, because the decoder refuses them.
func checkNulls(s map[string]any, v any, at string) error {
	switch v := v.(type) {
	case nil:
		if t, ok := s["type"].([]string); ok && slices.Contains(t, "null") {
			return nil
		}
		return fmt.Errorf("%s is null, which its type does not allow", at)
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(v)) {
			e, ok := props[k].(map[string]any)
			if !ok {
				e, ok = s["additionalProperties"].(map[string]any)
			}
			if !ok {
				continue
			}
			if err := checkNulls(e, v[k], at+"/"+pointerEscaper.Replace(k)); err != nil {
				return err
			}
		}
	case []any:
		items, _ := s["items"].(map[string]any)
		for i, e := range v {
			if err := checkNulls(items, e, at+"/"+strconv.Itoa(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// toStruct converts v to a Struct. encoding/json must encode v as an object. at is its JSON
// pointer. A Struct stores numbers as float64, so an integer that float64 cannot represent exactly
// is an error. It would otherwise change silently.
func toStruct(v any, at string) (*structpb.Struct, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := checkIntegers(doc, at); err != nil {
		return nil, err
	}
	s := &structpb.Struct{}
	return s, s.UnmarshalJSON(data)
}

// checkIntegers returns an error for an integer in v that float64 cannot represent exactly, which
// is possible beyond ±2^53. v is JSON decoded with UseNumber, and at is its JSON pointer.
func checkIntegers(v any, at string) error {
	switch v := v.(type) {
	case json.Number:
		i, ok := new(big.Int).SetString(string(v), 10)
		if !ok {
			return nil
		}
		if _, acc := new(big.Float).SetInt(i).Float64(); acc != big.Exact {
			return fmt.Errorf("%s: %s is an integer the protocol's JSON numbers do not hold exactly; keep it within ±2^53 or give it as a string", at, v)
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if err := checkIntegers(v[k], at+"/"+pointerEscaper.Replace(k)); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range v {
			if err := checkIntegers(e, at+"/"+strconv.Itoa(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// mustStruct converts a schema to a Struct. It goes through JSON, because structpb.NewStruct does
// not accept a []string.
func mustStruct(m map[string]any) *structpb.Struct {
	s, err := toStruct(m, "")
	if err != nil {
		panic(err)
	}
	return s
}
