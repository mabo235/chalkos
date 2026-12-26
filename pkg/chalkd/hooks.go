package chalkd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/hook/runner"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// hookService implements HookService on the node.
type hookService struct{ s *Server }

// changeRetry is how long a write hook's caller is told to wait when a change of the node holds the
// lock.
const changeRetry = 5 * time.Second

// callIDs matches the call IDs a caller may choose.
var callIDs = regexp.MustCompile(`^[0-9a-f]{8,32}$`)

// Run runs one hook. It checks the caller's role, looks for a write hook's recorded result, and
// validates the arguments. After the hook ran, it validates the answer and records a write hook's
// final result before it responds. A staged call uses the staged image's hook table and runs the
// hook from that image's store.
func (h hookService) Run(ctx context.Context, req *hookv1.RunRequest) (*hookv1.RunResponse, error) {
	s := h.s
	if req.CallId != "" && !callIDs.MatchString(req.CallId) {
		return nil, rpc.ReasonWith(connect.CodeInvalidArgument, reason.HookArgs, map[string]string{"hook": req.Hook}, "the call ID %q is not 8 to 32 lower-case hex digits", req.CallId)
	}
	if !req.Staged {
		return s.runHookOf(ctx, req, s.HookTable, "", "")
	}
	var resp *hookv1.RunResponse
	err := s.withStagedHooks(ctx, func(table *hook.Table, store, system string) error {
		var err error
		resp, err = s.runHookOf(ctx, req, table, store, system)
		return err
	})
	return resp, err
}

// runHookOf runs the hook in req from table. For a staged call, store and system are the staged
// image's store and NixOS system. Otherwise they are empty.
func (s *Server) runHookOf(ctx context.Context, req *hookv1.RunRequest, table *hook.Table, store, system string) (*hookv1.RunResponse, error) {
	entry, schema, ok := table.Hook(req.Hook)
	if !ok {
		return nil, rpc.ReasonWith(connect.CodeInvalidArgument, reason.HookArgs, map[string]string{"hook": req.Hook}, "%s", noHook(table, req.Hook))
	}
	if err := hookRole(ctx, req.Hook, pki.Role(entry.Role)); err != nil {
		return nil, err
	}
	write := schema.Effect == hookv1.HookSchema_EFFECT_WRITE
	// The console's calls are not fenced.
	if write && onConsole(ctx) {
		return nil, rpc.Errorf(connect.CodePermissionDenied, "the console may not run write hook %s", req.Hook)
	}
	if write {
		if err := checkResultKey(req.Run, req.Step); err != nil {
			return nil, rpc.ReasonWith(connect.CodeInvalidArgument, reason.HookArgs, map[string]string{"hook": req.Hook}, "write hook %s: %v", req.Hook, err)
		}
		if err := rpc.FenceStill(ctx); err != nil {
			return nil, err
		}
		// Reserve the step from here until its new result is recorded, so that two calls of the
		// same step do not both run the hook.
		release, err := s.hookSteps.reserve(ctx, req.Run, req.Step)
		if err != nil {
			return nil, err
		}
		defer release()
		recorded, by, err := s.hookResult(req.Run, req.Step)
		if err != nil {
			return nil, rpc.Errorf(connect.CodeInternal, "read the recorded result of step %s of run %s: %v", req.Step, req.Run, err)
		}
		if recorded != nil {
			if by != req.Hook {
				return nil, rpc.ReasonWith(connect.CodeInvalidArgument, reason.HookArgs, map[string]string{"hook": req.Hook}, "step %s of run %s holds the result of hook %s, not of %s", req.Step, req.Run, by, req.Hook)
			}
			recorded.Replayed = true
			return recorded, nil
		}
	}
	if err := s.checkSchema(table, req.Hook, "args", schema.Args, req.Args); err != nil {
		return nil, rpc.ReasonWith(connect.CodeInvalidArgument, reason.HookArgs, map[string]string{"hook": req.Hook}, "hook %s: its arguments: %v", req.Hook, err)
	}
	// A write hook holds the node's change lock, so no delivery changes the node while it runs. If
	// a delivery holds the lock, the caller gets a RETRY and nothing is recorded.
	if write {
		if !s.mu.TryLock() {
			return &hookv1.RunResponse{Result: hookv1.RunResponse_RESULT_RETRY, RetryAfter: durationpb.New(changeRetry),
				Message: fmt.Sprintf("the node is busy with %s", s.runningChange())}, nil
		}
		defer s.mu.Unlock()
		defer s.muBy.hold("write hook " + req.Hook)()
	}
	callID := cmp.Or(req.CallId, newCallID())
	c := hookCall{s: s, req: req, table: table, entry: entry, schema: schema, store: store, system: system, id: callID, self: s.NodeName(), peer: s.hookPeer(ctx)}
	resp, err := c.run(ctx)
	if notStarted, ok := errors.AsType[*notStartedError](err); ok {
		return nil, notStarted.err
	}
	if err != nil {
		return nil, rpc.ReasonWith(connect.CodeInternal, reason.HookFailed, map[string]string{"hook": req.Hook, "callId": callID}, "hook %s failed: %v", req.Hook, err)
	}
	resp.CallId = callID
	if write && resp.Result != hookv1.RunResponse_RESULT_RETRY {
		if err := s.recordHookResult(req.Hook, req.Run, req.Step, resp); err != nil {
			return nil, rpc.Errorf(connect.CodeInternal, "record the result of hook %s: %v", req.Hook, err)
		}
	}
	return resp, nil
}

// RunNodeHealthHook runs a node health hook of the running image on this node, whose name is node.
// It works like Run for a read hook, but has no caller, because the boot's health check needs it
// before fleet tools can reach the node. The run is boot-<boot ID> and the step is
// health/<node>/<hook>. With quiet, an OK answer is not logged, which suits Status's frequent
// checks.
func (s *Server) RunNodeHealthHook(ctx context.Context, node string, h NodeHook, quiet bool) (*hookv1.RunResponse, error) {
	table := s.HookTable
	entry, schema, ok := table.Hook(h.Name)
	if !ok {
		return nil, errors.New(noHook(table, h.Name))
	}
	if err := s.checkSchema(table, h.Name, "args", schema.Args, h.Args); err != nil {
		return nil, fmt.Errorf("its arguments: %w", err)
	}
	req := &hookv1.RunRequest{Hook: h.Name, Run: "boot-" + s.bootID(), Step: "health/" + node + "/" + h.Name, Target: node, Args: h.Args}
	c := hookCall{s: s, req: req, table: table, entry: entry, schema: schema, id: newCallID(), self: node, quietOK: quiet}
	resp, err := c.run(ctx)
	if err != nil {
		return nil, err
	}
	resp.CallId = c.id
	return resp, nil
}

// stepReservations has the runs and steps of write hooks that calls have reserved.
type stepReservations struct {
	mu   sync.Mutex
	held map[[2]string]chan struct{}
}

// reserve waits until no other call has the run's step, or ctx ends. The step is then reserved
// until release is called.
func (r *stepReservations) reserve(ctx context.Context, run, step string) (release func(), err error) {
	key := [2]string{run, step}
	for {
		r.mu.Lock()
		held, busy := r.held[key]
		if !busy {
			if r.held == nil {
				r.held = map[[2]string]chan struct{}{}
			}
			done := make(chan struct{})
			r.held[key] = done
			r.mu.Unlock()
			return func() {
				r.mu.Lock()
				delete(r.held, key)
				r.mu.Unlock()
				close(done)
			}, nil
		}
		r.mu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			// Report an exceeded deadline as such, because the caller's client treats it as no
			// answer.
			code := connect.CodeCanceled
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = connect.CodeDeadlineExceeded
			}
			return nil, rpc.Errorf(code, "wait for another call of step %s of run %s: %w", step, run, ctx.Err())
		}
	}
}

// notStartedError means that a hook did not start because its call's fence is no longer valid.
type notStartedError struct{ err error }

func (e *notStartedError) Error() string { return e.err.Error() }

// noHook returns the message for a hook called name that is not in the table.
func noHook(table *hook.Table, name string) string {
	if table == nil || len(table.Hooks) == 0 {
		return "the image declares no hooks"
	}
	return fmt.Sprintf("the image declares no hook %s; it declares %s", name, strings.Join(slices.Sorted(maps.Keys(table.Hooks)), ", "))
}

// hookPeer returns the call's verified client in the form a hook gets it, or nil without one, as on
// the console. A node peer's cluster is the node's own, because the call's admission checked it.
func (s *Server) hookPeer(ctx context.Context) *hookv1.Peer {
	cert := rpc.Peer(ctx)
	if cert == nil {
		return nil
	}
	role, _ := ctx.Value(roleKey{}).(pki.Role)
	p := &hookv1.Peer{Role: string(role), CommonName: cert.Subject.CommonName, DnsNames: cert.DNSNames, Fingerprint: pki.Fingerprint(cert.Raw)}
	for _, ip := range cert.IPAddresses {
		p.IpAddresses = append(p.IpAddresses, ip.String())
	}
	if role == pki.RoleNode && s.Certificate != nil {
		p.Cluster = s.Certificate.Cluster()
	}
	return p
}

// hookRole refuses a caller without the role the hook needs. A node peer may call only hooks of the
// node role, and nobody else may call those. The console runs as root and always passes, but may run
// read hooks only.
func hookRole(ctx context.Context, name string, need pki.Role) error {
	if onConsole(ctx) {
		return nil
	}
	if role, _ := ctx.Value(roleKey{}).(pki.Role); !role.Allows(need) {
		return rpc.Errorf(connect.CodePermissionDenied, "hook %s needs the %s role", name, need)
	}
	return nil
}

// readHook reports whether req may run unfenced. That is the case for a read hook in the running
// image's table. It is also the case for an unknown hook, which Run refuses anyway. A staged call
// is always fenced, because the authorizer does not know the effect of the staged image's hook.
func (s *Server) readHook(req any) bool {
	r, ok := req.(*hookv1.RunRequest)
	if !ok || r.Staged {
		return false
	}
	_, schema, ok := s.HookTable.Hook(r.Hook)
	return !ok || schema.Effect == hookv1.HookSchema_EFFECT_READ
}

// hookFenceRole checks the caller's role before the authorizer admits the token of a fenced call. A
// caller who may not run the hook can then not raise the node's fence with it. A staged call needs
// the operator role, because the authorizer does not read the staged image's table. Run also checks
// the staged hook's own role.
func (s *Server) hookFenceRole(ctx context.Context, req any) error {
	r, ok := req.(*hookv1.RunRequest)
	if !ok {
		return nil
	}
	need := pki.RoleOperator
	if entry, _, ok := s.HookTable.Hook(r.Hook); ok && !r.Staged {
		need = pki.Role(entry.Role)
	}
	return hookRole(ctx, r.Hook, need)
}

// withStagedHooks calls f with the staged image's hook table, store and NixOS system. It holds the
// lock of upgrades during the call, so the inactive slot does not change. It holds the lock of the
// node's changes only while it finds the image and mounts its store, so other calls can change the
// node while the hook runs.
func (s *Server) withStagedHooks(ctx context.Context, f func(table *hook.Table, store, system string) error) error {
	if !s.upgrading.TryLock() {
		return rpc.Errorf(connect.CodeAborted, "an upgrade, an image rollback or the rollback at a trial's deadline is running; run the staged hook once it ended")
	}
	defer s.upgrading.Unlock()
	defer s.upgradingBy.hold("a staged hook")()
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	staged, err := s.stagedImage()
	if err != nil {
		return fmt.Errorf("find the staged image: %w", err)
	}
	if staged == nil {
		return rpc.Errorf(connect.CodeFailedPrecondition, "no image is staged in the inactive slot")
	}
	return s.imageSlots().Read(ctx, staged, func(st imageStore, system string) error {
		data, err := st.ReadFile(filepath.Join(system, contract.DefaultDir, hook.TableFile))
		var table *hook.Table
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("read the staged image's hooks: %w", err)
		default:
			if table, err = hook.ParseTable(data); err != nil {
				return rpc.Errorf(connect.CodeFailedPrecondition, "the staged image's %w", err)
			}
		}
		// The store stays mounted without s.mu, because every reader of the inactive slot must hold
		// s.upgrading. Read takes s.mu again to unmount it.
		s.mu.Unlock()
		locked = false
		defer func() {
			s.mu.Lock()
			locked = true
		}()
		return f(table, st.Dir(), system)
	})
}

// newCallID returns a random call ID of 16 hex digits.
func newCallID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// hookCall is one call of a hook.
type hookCall struct {
	s      *Server
	req    *hookv1.RunRequest
	table  *hook.Table
	entry  hook.Entry
	schema *hookv1.HookSchema
	// store and system are the staged image's. They are empty unless the call is staged.
	store, system string
	id            string
	// self is the name of the node the hook runs on.
	self string
	// peer is the client whose call runs the hook. It is nil on the console and for chalkd's own
	// calls.
	peer *hookv1.Peer
	// quietOK keeps an OK answer out of the journal.
	quietOK bool
}

// maxCallLines limits the log lines of one call that chalkd writes to the journal.
const maxCallLines = 2000

// run runs the hook and checks its answer. Each line the hook logs goes to the journal unchanged
// and at once. The answer follows on a separate line.
func (c hookCall) run(ctx context.Context) (*hookv1.RunResponse, error) {
	emit := c.s.hookJournal(map[string]string{
		"CHALKOS_CALL_ID": c.id,
		"CHALKOS_FLAVOR":  c.table.Flavor,
		"CHALKOS_HOOK":    c.req.Hook,
		"CHALKOS_METHOD":  hookv1.ProgramRequest_METHOD_RUN.String(),
		"CHALKOS_ATTEMPT": strconv.FormatUint(uint64(c.req.Attempt), 10),
	})
	log := callLog{emit: emit, prefix: fmt.Sprintf("%s attempt %d: ", c.req.Hook, c.req.Attempt)}
	lines := &runner.Lines{Emit: log.add}
	resp, err := c.answer(ctx, lines)
	lines.Close()
	if _, ok := errors.AsType[*notStartedError](err); ok {
		return nil, err
	}
	if err != nil {
		msg := err.Error()
		emit(runner.Line{Priority: 3, Message: c.req.Hook + " failed: " + msg})
		if len(log.tail) > 0 {
			msg += "; its last log lines:\n  " + strings.Join(log.tail, "\n  ")
		}
		return nil, errors.New(msg)
	}
	if resp.Result == hookv1.RunResponse_RESULT_DENIED {
		resp.LogTail = log.tail
	}
	if !c.quietOK || resp.Result != hookv1.RunResponse_RESULT_OK {
		emit(runner.Line{Priority: 6, Message: fmt.Sprintf("%s answered %s: %s", c.req.Hook, resp.Result, resp.Message)})
	}
	return resp, nil
}

// callLog writes a call's log lines to the journal with the call's prefix, up to maxCallLines. It
// keeps the last runner.TailLines for the answer.
type callLog struct {
	emit   func(runner.Line)
	prefix string
	n      int
	tail   []string
}

func (l *callLog) add(line runner.Line) {
	if len(l.tail) == runner.TailLines {
		l.tail = slices.Delete(l.tail, 0, 1)
	}
	l.tail = append(l.tail, line.Message)
	l.n++
	switch {
	case l.n <= maxCallLines:
		line.Message = l.prefix + line.Message
		l.emit(line)
	case l.n == maxCallLines+1:
		l.emit(runner.Line{Priority: 4, Message: fmt.Sprintf("chalkos: the hook logged more than %d lines; the rest are dropped", maxCallLines)})
	}
}

// answer runs the hook within its timeout and checks its answer against the schema. It checks the
// call's fence again just before the hook starts. If a newer token was admitted by then, the hook
// does not start and the error is a *notStartedError.
func (c hookCall) answer(ctx context.Context, lines io.Writer) (*hookv1.RunResponse, error) {
	timeout := c.schema.Timeout.AsDuration()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	preq := &hookv1.ProgramRequest{
		ApiVersion: hook.APIVersion,
		Method:     hookv1.ProgramRequest_METHOD_RUN,
		CallId:     c.id,
		Deadline:   timestamppb.New(deadline),
		Run:        c.req,
		Self:       c.self,
		Peer:       c.peer,
	}
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, &notStartedError{err}
	}
	var resp *hookv1.RunResponse
	var err error
	resp, err = c.program(ctx, preq, timeout, lines)
	// An answer after the deadline does not count, even a successful one.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("it ran longer than its timeout %s", timeout)
	}
	if err != nil {
		return nil, err
	}
	return resp, c.check(resp)
}

// program runs a hook program as a transient unit.
func (c hookCall) program(ctx context.Context, preq *hookv1.ProgramRequest, timeout time.Duration, stderr io.Writer) (*hookv1.RunResponse, error) {
	argv := c.entry.Program
	stdin, err := protojson.Marshal(preq)
	if err != nil {
		return nil, err
	}
	r := c.req
	materials, err := c.s.grantHookMaterials(c.table, r.Hook)
	if err != nil {
		return nil, fmt.Errorf("grant the hook its materials: %w", err)
	}
	out, err := c.s.hookRunner().Run(ctx, runner.Program{
		Name: r.Hook, CallID: c.id, Argv: argv, Sandbox: c.entry.Sandbox, Store: c.store, Timeout: timeout, Stdin: stdin, Materials: materials,
		Env: map[string]string{
			"CHALKOS_CALL_ID": c.id,
			"CHALKOS_FLAVOR":  c.table.Flavor,
			"CHALKOS_HOOK":    r.Hook,
			"CHALKOS_RUN":     r.Run,
			"CHALKOS_STEP":    r.Step,
			"CHALKOS_ATTEMPT": strconv.FormatUint(uint64(r.Attempt), 10),
		},
	}, stderr)
	if err != nil {
		return nil, err
	}
	return decodeProgramResponse(out)
}

// decodeProgramResponse reads the output of a program, which must be one ProgramResponse with a
// RunResponse.
func decodeProgramResponse(out []byte) (*hookv1.RunResponse, error) {
	dec := json.NewDecoder(bytes.NewReader(out))
	var doc json.RawMessage
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("it printed no response")
		}
		return nil, fmt.Errorf("its response: %w", err)
	}
	if len(bytes.TrimSpace(out[dec.InputOffset():])) > 0 {
		return nil, errors.New("it printed more than one JSON document")
	}
	var resp hookv1.ProgramResponse
	if err := protojson.Unmarshal(doc, &resp); err != nil {
		return nil, fmt.Errorf("its response: %w", err)
	}
	if resp.GetRun() == nil {
		return nil, errors.New("its response holds no run")
	}
	return resp.GetRun(), nil
}

// check refuses an answer that its schema does not allow. A reason without a domain gets the
// flavor's.
func (c hookCall) check(resp *hookv1.RunResponse) error {
	switch resp.Result {
	case hookv1.RunResponse_RESULT_UNSPECIFIED:
		return errors.New("it gave no result")
	case hookv1.RunResponse_RESULT_OK:
	case hookv1.RunResponse_RESULT_RETRY:
		if resp.RetryAfter.AsDuration() <= 0 {
			return errors.New("it answered RESULT_RETRY without a delay")
		}
	case hookv1.RunResponse_RESULT_DENIED:
		if resp.Reason == nil {
			return errors.New("it answered RESULT_DENIED without a reason")
		}
		name := resp.Reason.GetReason()
		if d := resp.Reason.GetDomain(); d != "" {
			name = d + "/" + name
		}
		if !slices.Contains(c.schema.Reasons, name) {
			return fmt.Errorf("it denied with %s, which it does not declare (it declares: %s)", name, strings.Join(c.schema.Reasons, ", "))
		}
		if resp.Reason.Domain == "" {
			resp.Reason.Domain = c.table.Flavor
		}
	default:
		return fmt.Errorf("it gave the unknown result %d", resp.Result)
	}
	resp.Replayed, resp.LogTail = false, nil
	if resp.Result == hookv1.RunResponse_RESULT_OK || resp.Facts != nil {
		if err := c.s.checkSchema(c.table, c.req.Hook, "facts", c.schema.Facts, resp.Facts); err != nil {
			return fmt.Errorf("its facts: %w", err)
		}
	}
	return nil
}

// compiledKey identifies a schema of a hook in the running image's table.
type compiledKey struct{ hook, which string }

// checkSchema validates v against the JSON Schema of the hook's arguments or facts, as which says.
// A nil v counts as an empty object. The running image's schemas are compiled only once.
func (s *Server) checkSchema(table *hook.Table, name, which string, schema, v *structpb.Struct) error {
	var compiled *jsonschema.Schema
	key := compiledKey{name, which}
	if cached, ok := s.hookSchemas.Load(key); ok && table == s.HookTable {
		compiled = cached.(*jsonschema.Schema)
	} else {
		var err error
		if compiled, err = compileSchema(schema); err != nil {
			return fmt.Errorf("its schema: %w", err)
		}
		if table == s.HookTable {
			s.hookSchemas.Store(key, compiled)
		}
	}
	value, err := schemaValue(v)
	if err != nil {
		return err
	}
	return compiled.Validate(value)
}

// compileSchema compiles a JSON Schema. A missing schema counts as the empty one, which allows
// anything.
func compileSchema(schema *structpb.Struct) (*jsonschema.Schema, error) {
	doc, err := schemaValue(schema)
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("schema.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("schema.json")
}

// schemaValue converts s to the form jsonschema decodes from JSON, with exact numbers. A nil s
// becomes an empty object.
func schemaValue(s *structpb.Struct) (any, error) {
	if s == nil {
		s = &structpb.Struct{}
	}
	data, err := s.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(data))
}

// hookRunner returns the runner of hook programs. It uses transient units unless a test replaced
// it.
func (s *Server) hookRunner() runner.Runner {
	if s.HookRunner != nil {
		return s.HookRunner
	}
	return runner.Systemd{}
}

// hookJournal opens the journal for a call with the given fields.
func (s *Server) hookJournal(fields map[string]string) func(runner.Line) {
	if s.HookJournal != nil {
		return s.HookJournal(fields)
	}
	return (&runner.Journal{Identifier: "chalkos-hook", Fields: fields}).Emit
}

// grantHookMaterials copies the materials granted to the table's hooks from the node's to
// RunDir/hooks/materials/<hook>, readable only by root. It returns the directory of the hook called
// name, or "" if that hook is granted none. Every call copies the materials for all hooks of the
// table again. The copies then follow the node's materials, and a hook that lost its grant loses
// its copies.
func (s *Server) grantHookMaterials(table *hook.Table, name string) (string, error) {
	grants := map[string][]string{}
	for hookName, e := range table.Hooks {
		if len(e.Materials) > 0 {
			grants[hookName] = e.Materials
		}
	}
	if len(grants[name]) == 0 {
		return "", nil
	}
	runDir := filepath.Join(s.Loader.RunDir, "hooks")
	s.hookGrants.Lock()
	defer s.hookGrants.Unlock()
	if _, err := materials.Grant(runDir, grants, materialsDir(s.Paths.StateDir), s.Loader.NodeFiles); err != nil {
		return "", err
	}
	return materials.GrantDir(runDir, name), nil
}
