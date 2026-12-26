package rotation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
)

// descriptorRotations runs the rotation of a material or group as the flavor's descriptor declares
// it (orchestration.Rotation).
//
// In every phase, the nodes selected by each take their turn one at a time:
//  1. before must pass on the node.
//  2. The node gets its materials.
//  3. The hooks run on it. A hook that answers RETRY is asked again.
//  4. The node is done once it holds its materials and gate passes on it.
//
// The other holders then get their materials side by side. Once every node applied the refresh
// phase, the refresh hook runs. The finish waits until finishAfter has passed since the switch, and
// for each of finishGuards.
type descriptorRotations struct {
	c   *orchestration.Compiled
	rot orchestration.Rotation
}

var _ rotations = descriptorRotations{}

// descriptorRotationOf returns the rotation of t that the bundle's descriptor declares, and false
// if it declares none.
func descriptorRotationOf(b *orchestration.Bundle, t clustersecrets.Target) (descriptorRotations, bool, error) {
	if b == nil || b.Descriptor == nil {
		return descriptorRotations{}, false, nil
	}
	rot, ok := b.Descriptor.Rotations[t.Name]
	if !ok {
		return descriptorRotations{}, false, nil
	}
	c, err := orchestration.Compile(b)
	if err != nil {
		return descriptorRotations{}, false, err
	}
	return descriptorRotations{c: c, rot: rot}, true, nil
}

// runVars are the variables for a rotation's expressions: the cluster, the rotation, and the nodes
// that take part, by name, with their roles.
type runVars struct {
	nodes    map[string]map[string]any
	cluster  map[string]any
	rotation map[string]any
}

func (x descriptorRotations) varsOf(r *Run) runVars {
	flavor := x.c.Bundle.Descriptor.Flavor
	v := runVars{nodes: map[string]map[string]any{}}
	var list []any
	for _, n := range r.Nodes() {
		node := orchestration.DeclaredNode(flavor, n.Name, n.Documents)
		node["role"] = x.c.DeclaredRoles(node)
		v.nodes[n.Name] = node
		list = append(list, node)
	}
	rot := r.Rotation()
	materials := []any{}
	for _, m := range rot.Materials {
		materials = append(materials, m)
	}
	v.cluster = map[string]any{"name": r.cluster, "nodes": list}
	v.rotation = map[string]any{"target": rot.Target, "phase": string(rot.Phase), "materials": materials,
		"accepted": rot.Accepted, "switched": rot.Switched, "refreshed": rot.Refreshed}
	return v
}

// of returns the variables for an expression about the node on. target is empty for a step without
// a target.
func (v runVars) of(on, target string) map[string]any {
	vars := map[string]any{"node": v.nodes[on], "role": v.nodes[on]["role"], "cluster": v.cluster, "rotation": v.rotation}
	if target != "" {
		vars["target"] = v.nodes[target]
	}
	return vars
}

// inTurn returns the participating nodes that each selects, in the order the caller passed.
func (x descriptorRotations) inTurn(r *Run, v runVars) ([]string, error) {
	var names []string
	for _, n := range r.Nodes() {
		ok := true
		if x.rot.Each != "" {
			var err error
			if ok, err = x.c.Bool(orchestration.PlaceRotation, x.rot.Each, v.of(n.Name, n.Name)); err != nil {
				return nil, fmt.Errorf("%s: each %q: %w", n.Name, x.rot.Each, err)
			}
		}
		if ok {
			names = append(names, n.Name)
		}
	}
	return names, nil
}

// CheckStart refuses a rotation if each selects none of the participating nodes.
func (x descriptorRotations) CheckStart(_ context.Context, r *Run) error {
	names, err := x.inTurn(r, x.varsOf(r))
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("the rotation of %s runs on the nodes its each %q selects, and it selects none of the nodes of cluster %s", r.Target(), x.rot.Each, r.cluster)
	}
	return nil
}

// Converge takes the nodes selected by each through the phase one at a time. It then delivers the
// materials of the other holders side by side. In the refresh phase it finally runs the refresh
// hook.
func (x descriptorRotations) Converge(ctx context.Context, r *Run) ([]NodeWait, error) {
	rot := r.Rotation()
	v := x.varsOf(r)
	names, err := x.inTurn(r, v)
	if err != nil {
		return nil, err
	}
	phase := string(rot.Phase)
	c := Convergence{
		What: "to apply the " + phase + " phase",
		Done: "%s applied the " + phase + " phase",
		Deliver: func(ctx context.Context, name string) error {
			if err := r.DeliverMaterials(ctx, name); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, r.Timeout())
			defer cancel()
			for i, s := range x.rot.Hooks {
				if err := x.untilAnswered(ctx, r, v, s, fmt.Sprintf("hooks[%d]", i), name); err != nil {
					return err
				}
			}
			return nil
		},
		Check: func(ctx context.Context, name string, st *nodev1.StatusResponse) error {
			if err := holds(r, name, st); err != nil {
				return err
			}
			if x.rot.Gate != nil {
				_, err := x.call(ctx, r, v, *x.rot.Gate, "gate", name, name)
				return err
			}
			return nil
		},
	}
	ready := func(ctx context.Context, name string) *NodeWait {
		if x.rot.Before == nil {
			return nil
		}
		if _, err := x.call(ctx, r, v, *x.rot.Before, "before", name, name); err != nil {
			return &NodeWait{Node: name, What: fmt.Sprintf("%s to pass on %s", x.rot.Before.Hook, name), Err: err}
		}
		return nil
	}
	if waits := r.ConvergeInTurn(ctx, names, c, ready); len(waits) > 0 {
		return waits, nil
	}
	holders, err := r.holders(func(name string) bool { return !slices.Contains(names, name) })
	if err != nil {
		return nil, err
	}
	if waits := r.Converge(ctx, holders, materialConvergence(r)); len(waits) > 0 {
		return waits, nil
	}
	if rot.Phase != clustersecrets.PhaseRefresh || rot.Applied || x.rot.Refresh == nil {
		return nil, nil
	}
	return x.runRefresh(ctx, r, v, "refresh")
}

// untilAnswered calls a step of hooks on the node during its turn. After a RETRY it waits for the
// delay and calls again, until ctx ends, because these hooks are part of the node's delivery.
func (x descriptorRotations) untilAnswered(ctx context.Context, r *Run, v runVars, s orchestration.Step, path, name string) error {
	for {
		_, err := x.call(ctx, r, v, s, path, name, name)
		retry, ok := errors.AsType[*hookcall.Retry](err)
		if !ok {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), retry)
		case <-time.After(max(retry.After, time.Second)):
		}
	}
}

// runRefresh runs the refresh hook under the step name. A RETRY is returned as a wait. A DENIED or
// a failed hook is an error and stops the phase.
func (x descriptorRotations) runRefresh(ctx context.Context, r *Run, v runVars, step string) ([]NodeWait, error) {
	on, err := x.onAll(ctx, r, v, *x.rot.Refresh, step)
	if retry, ok := errors.AsType[*hookcall.Retry](err); ok {
		return []NodeWait{{Node: on, What: fmt.Sprintf("%s to finish on %s", x.rot.Refresh.Hook, on), Err: retry}}, nil
	}
	return nil, err
}

// holds checks that the node holds its materials as the secrets have them now, and that the units
// granted the rotation's materials have restarted with them. Leaves of the rotation's materials must
// be renewed too (see leavesRenewed). For other leaves only their presence counts, because
// deliveries renew leaves that are due and rotations do not.
func holds(r *Run, name string, st *nodev1.StatusResponse) error {
	n, err := r.node(name)
	if err != nil {
		return err
	}
	cut, err := r.cut(n)
	if err != nil {
		return err
	}
	if !sdkmaterials.Held(st.GetMaterials(), cut) {
		return errors.New("holds other materials than the secrets give it")
	}
	if err := r.leavesRenewed(n, cut, st.GetMaterials()); err != nil {
		return err
	}
	units, err := r.unitsGranted(name, r.Rotation().Materials)
	if err != nil {
		return err
	}
	return UnitsRestarted(name, st, units)
}

func (descriptorRotations) Complete(context.Context, *Run) error { return nil }

// FinishGuards returns the guards that still hold the finish. finishAfter holds until that time has
// passed since the switch. Each of finishGuards holds until its hook answers OK. They are sorted by
// key. With finishNow, an overridable hook guard is returned without calling its hook, and the
// driver passes it.
func (x descriptorRotations) FinishGuards(ctx context.Context, r *Run, finishNow bool) ([]Guard, error) {
	v := x.varsOf(r)
	rot := r.Rotation()
	var guards []Guard
	if x.rot.FinishAfter != "" {
		d, err := x.c.Duration(orchestration.PlaceRotationFinish, x.rot.FinishAfter, map[string]any{"cluster": v.cluster, "rotation": v.rotation})
		if err != nil {
			return nil, fmt.Errorf("finishAfter: %w", err)
		}
		if until := rot.Switched.Add(d); time.Now().Before(until) {
			guards = append(guards, Guard{Kind: GuardTime, Name: "finishAfter", Until: until, Overridable: true,
				Reason: fmt.Sprintf("the old value is in use until %s, %s after the switch", until.UTC().Format(time.RFC3339), d)})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(x.rot.FinishGuards)) {
		fg := x.rot.FinishGuards[name]
		g := Guard{Kind: GuardHook, Name: name, Overridable: fg.CanOverride()}
		if finishNow && g.Overridable {
			g.Reason = "not asked"
			guards = append(guards, g)
			continue
		}
		if g.Hook = x.askGuard(ctx, r, v, name, fg); g.Hook == nil {
			continue
		}
		g.Reason = g.Hook.Message
		g.Overdue = fg.ExpectWithin > 0 && !rot.Refreshed.IsZero() && time.Since(rot.Refreshed) > time.Duration(fg.ExpectWithin)
		guards = append(guards, g)
	}
	return guards, nil
}

// askGuard calls the guard's hook within its timeout and returns its answer, or nil once it
// answered OK on all its nodes. With refreshOnRetry, a RETRY also runs the refresh hook again, at
// most once per Timeout.
//
// A hook that fails, runs out of time or reaches no node counts as UNANSWERED. The guard then keeps
// holding, but never fails the rotation.
func (x descriptorRotations) askGuard(ctx context.Context, r *Run, v runVars, name string, fg orchestration.FinishGuard) *HookAnswer {
	timeout := cmp.Or(time.Duration(fg.Timeout), orchestration.DefaultGuardTimeout)
	callCtx, cancel := context.WithTimeout(ctx, min(timeout, r.Timeout()))
	defer cancel()
	on, err := x.onAll(callCtx, r, v, fg.Step, "finishGuards."+name)
	if err == nil {
		return nil
	}
	a := &HookAnswer{Hook: fg.Hook, Node: on}
	denied, isDenied := errors.AsType[*hookcall.Denied](err)
	retry, isRetry := errors.AsType[*hookcall.Retry](err)
	switch {
	case isRetry:
		a.Answer, a.Message, a.After = "RETRY", retry.Message, retry.After
		last := r.Last("refresh again")
		if fg.RefreshOnRetry && x.rot.Refresh != nil && (last.IsZero() || time.Since(last) >= r.Timeout()) {
			r.Done("refresh again")
			if _, err := x.runRefresh(ctx, r, v, fmt.Sprintf("refresh-%d", time.Now().UnixNano())); err != nil {
				a.Message += "; running refresh again failed: " + err.Error()
			}
		}
	case isDenied:
		// Drop the domain of the reason. It is the flavor's own, and the guard already identifies
		// the hook.
		reason := denied.Reason
		if _, name, ok := strings.Cut(reason, "/"); ok {
			reason = name
		}
		a.Answer, a.Message = "DENIED "+reason, denied.Message
	default:
		a.Answer, a.Message = "UNANSWERED", err.Error()
	}
	return a
}

func (descriptorRotations) Finished(clustersecrets.Target) (string, string) {
	return "every holder has the new value only", ""
}

// onAll runs a step with on.anyOf or on.each and passes once it answered OK on all its nodes. It
// returns the node of the last call.
func (x descriptorRotations) onAll(ctx context.Context, r *Run, v runVars, s orchestration.Step, path string) (string, error) {
	return x.on(ctx, r, v, s, path, func(*hookcall.Answer) {})
}

// on runs a step without a target. With on.anyOf it runs on the first selected node that answers.
// With on.each it runs on every selected node, in the order the caller passed, and stops at the
// first answer that is not OK. on passes each OK answer to ok and returns the node of the last
// call.
func (x descriptorRotations) on(ctx context.Context, r *Run, v runVars, s orchestration.Step, path string, ok func(*hookcall.Answer)) (string, error) {
	expr := s.On.AnyOf
	if expr == "" {
		expr = s.On.Each
	}
	var names []string
	for _, n := range r.Nodes() {
		match, err := x.c.Bool(orchestration.PlaceRotation, expr, v.of(n.Name, ""))
		if err != nil {
			return n.Name, fmt.Errorf("%s: on %q: %w", n.Name, expr, err)
		}
		if match {
			names = append(names, n.Name)
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("%s: no node of cluster %s is one of %q", path, r.cluster, expr)
	}
	if s.On.Each != "" {
		for _, name := range names {
			a, err := x.call(ctx, r, v, s, path, name, "")
			if err != nil {
				return name, err
			}
			ok(a)
		}
		return names[len(names)-1], nil
	}
	write := x.c.Bundle.Writes(s.Hook)
	var last error
	for _, name := range names {
		a, err := x.call(ctx, r, v, s, path, name, "")
		if err == nil {
			ok(a)
			return name, nil
		}
		// Any answer from a node ends the step, even a refusal. An unreachable node may be skipped
		// for a read. For a write it may be skipped only if the call was never sent, since the node
		// may otherwise have run the hook.
		if answered(err) || write && !client.NotSent(err) || !write && client.FromNode(err) || ctx.Err() != nil {
			return name, err
		}
		last = err
	}
	return names[len(names)-1], last
}

// answered reports whether err is the hook's own answer or failure. Other errors mean that the call
// did not get an answer from the hook.
func answered(err error) bool {
	_, denied := errors.AsType[*hookcall.Denied](err)
	_, retry := errors.AsType[*hookcall.Retry](err)
	_, failed := errors.AsType[*hookcall.Failed](err)
	return denied || retry || failed
}

// call calls the step's hook once on the node on, about target, and reports a line about the answer
// once. target is empty for a step without a target. The arguments are evaluated for these nodes.
// The call carries the rotation's run ID, and path identifies the step within the phase.
//
// A step whose when is false counts as OK without a call. A DENIED counts as OK if its reason is in
// the step's done list. RETRY, any other DENIED and a failed hook are returned as the errors of
// hookcall.
func (x descriptorRotations) call(ctx context.Context, r *Run, v runVars, s orchestration.Step, path, on, target string) (*hookcall.Answer, error) {
	rot := r.Rotation()
	vars := v.of(on, target)
	if s.When != "" {
		ok, err := x.c.Bool(orchestration.PlaceRotation, s.When, vars)
		if err != nil || !ok {
			return &hookcall.Answer{}, err
		}
	}
	args := map[string]any{}
	for name, e := range s.Args {
		val, err := x.c.Eval(orchestration.PlaceRotation, e, vars)
		if err != nil {
			return nil, fmt.Errorf("%s: the argument %s: %w", s.Hook, name, err)
		}
		args[name] = val
	}
	in, err := structpb.NewStruct(args)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout())
	defer cancel()
	var a *hookcall.Answer
	err = r.Call(ctx, on, func(conn *client.Conn) error {
		var err error
		a, err = hookcall.Call(ctx, conn, hookcall.Request{
			Hook: s.Hook, Cluster: r.cluster, Run: runID(r.cluster, rot), Step: string(rot.Phase) + "/" + path, Target: target, Args: in,
		})
		return err
	})
	about := ""
	if target != "" {
		about = target + ": "
	}
	word, message := "OK", ""
	denied, isDenied := errors.AsType[*hookcall.Denied](err)
	retry, isRetry := errors.AsType[*hookcall.Retry](err)
	switch {
	case err == nil:
		message = a.Message
	case isDenied && denied.Done(s.Done):
		word, message, err, a = "DENIED "+denied.Reason+" (done)", denied.Message, nil, &hookcall.Answer{Message: denied.Message}
	case isDenied:
		word, message = "DENIED "+denied.Reason, denied.Message
	case isRetry:
		word, message = "RETRY", retry.Message
	default:
		return nil, err
	}
	r.SayOnce("  %s%s %s on %s: %s %q", about, path, s.Hook, on, word, message)
	return a, err
}

// runID returns the run ID for a rotation's hook calls. chalkd keeps the result of a write hook
// under it. The begin time makes it unique per rotation.
func runID(cluster string, rot clustersecrets.Rotation) string {
	return fmt.Sprintf("rotate-%s-%s-%d", cluster, rot.Target, rot.Begun.UnixNano())
}
