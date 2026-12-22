// Package phase runs the actions of a descriptor phase outside an engine run. Examples are the
// remove phase of chalkctl node remove and the revoke phase of a revocation. Each action calls a
// hook through HookService. It runs on the target, on the first node of its on.anyOf that answers,
// or on every node of its on.each.
package phase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
)

// Node is a node of the cluster. Its desired documents determine its roles.
type Node struct {
	Name      string
	Documents []config.Document
}

// Runner runs actions on a cluster's nodes.
type Runner struct {
	Compiled *orchestration.Compiled
	// Cluster is the cluster's name. Run is the run ID sent with each call. chalkd keeps the result
	// of a write hook under it.
	Cluster, Run string
	// Nodes are the cluster's nodes, in the order in which an on.anyOf tries them.
	Nodes []Node
	// Call runs fn on a connection to the node. Its error includes the node's name.
	Call func(ctx context.Context, node string, fn func(conn *client.Conn) error) error
	// Say, when set, receives a line for each answer.
	Say func(format string, args ...any)
	// Steps has the OK answers of the actions, by hook, as {"facts": …, "message": …}. The
	// clusterId expression of a bootstrap reads them. Actions sets it.
	Steps map[string]any
}

// Actions runs the steps of the phase in order. target is the node they are about, or empty for
// none. extra adds variables to those of place, such as entry for the revoke phase.
//
// After a RETRY it asks again once the delay has passed, until ctx ends. A DENIED counts as OK if
// its reason is in the step's done list. Any other DENIED and a failed hook stop the phase.
func (r *Runner) Actions(ctx context.Context, phase string, place orchestration.Place, steps []orchestration.Step, target string, extra map[string]any) error {
	vars := r.vars(target, extra)
	for i, s := range steps {
		if s.When != "" {
			ok, err := r.Compiled.Bool(place, s.When, vars(target))
			if err != nil {
				return fmt.Errorf("%s: when %q: %w", s.Hook, s.When, err)
			}
			if !ok {
				continue
			}
		}
		if err := r.step(ctx, fmt.Sprintf("%s/%d-%s", phase, i, s.Hook), place, s, target, vars); err != nil {
			return err
		}
	}
	return nil
}

// vars returns a function that gives the variables for an expression evaluated on a node: node,
// role, target, cluster and those in extra.
func (r *Runner) vars(target string, extra map[string]any) func(node string) map[string]any {
	flavor := r.Compiled.Bundle.Descriptor.Flavor
	nodes := map[string]map[string]any{}
	var list []any
	for _, n := range r.Nodes {
		node := orchestration.DeclaredNode(flavor, n.Name, n.Documents)
		node["role"] = r.Compiled.DeclaredRoles(node)
		nodes[n.Name] = node
		list = append(list, node)
	}
	cluster := map[string]any{"name": r.Cluster, "nodes": list}
	return func(name string) map[string]any {
		v := map[string]any{"cluster": cluster}
		if n, ok := nodes[name]; ok {
			v["node"], v["role"] = n, n["role"]
		}
		if t, ok := nodes[target]; ok {
			v["target"] = t
		}
		for k, e := range extra {
			v[k] = e
		}
		return v
	}
}

// step runs one step on the nodes its on selects.
func (r *Runner) step(ctx context.Context, step string, place orchestration.Place, s orchestration.Step, target string, vars func(string) map[string]any) error {
	if s.On.Target {
		return r.call(ctx, step, place, s, target, target, vars)
	}
	expr := s.On.AnyOf
	if expr == "" {
		expr = s.On.Each
	}
	var names []string
	for _, n := range r.Nodes {
		ok, err := r.Compiled.Bool(place, expr, vars(n.Name))
		if err != nil {
			return fmt.Errorf("%s: %s: on %q: %w", s.Hook, n.Name, expr, err)
		}
		if ok {
			names = append(names, n.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("%s: no node of cluster %s is one of %q", s.Hook, r.Cluster, expr)
	}
	if s.On.Each != "" {
		for _, name := range names {
			if err := r.call(ctx, step, place, s, name, target, vars); err != nil {
				return err
			}
		}
		return nil
	}
	write := r.Compiled.Bundle.Writes(s.Hook)
	var err error
	for _, name := range names {
		if err = r.call(ctx, step, place, s, name, target, vars); err == nil {
			return nil
		}
		// Any answer from a node ends the step, even a refusal. An unreachable node may be skipped
		// for a read. For a write it may be skipped only if the call was never sent, since the node
		// may otherwise have run the hook.
		if answered(err) || write && !client.NotSent(err) || !write && client.FromNode(err) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

// answered reports whether err is the hook's own answer or failure.
func answered(err error) bool {
	_, denied := errors.AsType[*hookcall.Denied](err)
	_, failed := errors.AsType[*hookcall.Failed](err)
	return denied || failed
}

// call calls the step's hook on the node on, about target. After a RETRY it waits for the delay and
// calls again.
func (r *Runner) call(ctx context.Context, step string, place orchestration.Place, s orchestration.Step, on, target string, vars func(string) map[string]any) error {
	args := map[string]any{}
	for name, e := range s.Args {
		v, err := r.Compiled.Eval(place, e, vars(on))
		if err != nil {
			return fmt.Errorf("%s: the argument %s: %w", s.Hook, name, err)
		}
		args[name] = v
	}
	in, err := structpb.NewStruct(args)
	if err != nil {
		return err
	}
	for attempt := uint32(1); ; attempt++ {
		var a *hookcall.Answer
		err := r.Call(ctx, on, func(conn *client.Conn) error {
			var err error
			a, err = hookcall.Call(ctx, conn, hookcall.Request{
				Hook: s.Hook, Cluster: r.Cluster, Run: r.Run, Step: step, Target: target, Args: in, Attempt: attempt,
			})
			return err
		})
		denied, isDenied := errors.AsType[*hookcall.Denied](err)
		retry, isRetry := errors.AsType[*hookcall.Retry](err)
		switch {
		case err == nil:
			r.say("%s on %s: OK %q", s.Hook, on, a.Message)
			if r.Steps == nil {
				r.Steps = map[string]any{}
			}
			facts := a.Facts
			if facts == nil {
				facts = map[string]any{}
			}
			r.Steps[s.Hook] = map[string]any{"facts": facts, "message": a.Message}
			return nil
		case isDenied && denied.Done(s.Done):
			r.say("%s on %s: DENIED %s (done) %q", s.Hook, on, denied.Reason, denied.Message)
			return nil
		case !isRetry:
			return err
		}
		r.say("%s on %s: RETRY %q", s.Hook, on, retry.Message)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), retry)
		case <-time.After(max(retry.After, time.Second)):
		}
	}
}

func (r *Runner) say(format string, args ...any) {
	if r.Say != nil {
		r.Say(format, args...)
	}
}
