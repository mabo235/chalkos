package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// runStep runs the step s of phase ph, a gate or an action, for target. on decides where it runs:
// on the target, on one node of on.anyOf, or on every node of on.each, at most maxParallel at once.
// The node chosen for on.anyOf is pinned in the record and kept across a resume.
//
// Each call is HookService.Run with the run's cluster and ID and the step's name. The arguments are
// evaluated for the node on which it runs. The answers have these effects:
//
//   - RETRY is asked again after its delay.
//   - DENIED with a reason in done counts as OK.
//   - Any other DENIED is retried until the phase's timeout for a gate, and ends the run for an
//     action.
//
// A disruptive gate whose condition holds passes only with AllowDisruption, and then without its
// hook.
func (p *descriptorPolicy) runStep(ctx context.Context, x Exec, ph Phase, gate bool, s orchestration.Step, target string) error {
	step := x.(exec).step
	if s.Disruptive != nil {
		holds, reason, err := p.disruption(s, target)
		switch {
		case err != nil:
			return poll.Permanent{Err: err}
		case holds && !p.e.req.AllowDisruption:
			return poll.Permanent{Err: &DisruptionError{Reasons: []string{reason}}}
		case holds:
			p.say(step, "", fmt.Sprintf("%s: %s gate %s: disruptive, allowed: %q", target, ph, s.Hook, reason))
			return nil
		}
	}
	call := func(ctx context.Context, node string, conn *client.Conn) error {
		return p.call(ctx, conn, ph, gate, s, step, node, target)
	}
	switch {
	case s.On.AnyOf != "":
		names, err := p.matching(s.On.AnyOf, target)
		if err != nil {
			return poll.Permanent{Err: err}
		}
		// A write asks its pinned node again even if the selector no longer matches it, because
		// that node may have run it. Once a call may have reached the node, no other node is asked,
		// even if a later call does not reach it.
		write := p.writes(s.Hook)
		pin := p.e.choice(step)
		sent := write && pin.Sent
		switch {
		case sent:
			names = []string{pin.Node}
		case len(names) == 0:
			return fmt.Errorf("%s: no node of the cluster is one of %s's on.anyOf %q", target, s.Hook, s.On.AnyOf)
		case write && pin.Node != "" && !slices.Contains(names, pin.Node):
			names = append([]string{pin.Node}, names...)
		}
		// A node that answered, whatever the answer, is the step's node. A read moves on from a
		// node that it did not reach. A write moves on only if its call never left the client,
		// because the node may otherwise have run it and the answer was lost. A call that could not
		// be made, for example because its arguments do not evaluate, would fail on every node, so
		// it does not move on.
		_, err = p.e.viaNodes(ctx, step, write, names, func(err error) bool {
			_, answer := errors.AsType[hookAnswer](err)
			_, permanent := errors.AsType[poll.Permanent](err)
			if answer || permanent {
				return false
			}
			if write {
				return client.NotSent(err)
			}
			return !client.FromNode(err)
		}, func(name string, conn *client.Conn) error {
			return call(ctx, name, conn)
		})
		// If the call of a write may have reached its node, ask that node again. It returns the
		// result that it kept.
		_, answer := errors.AsType[hookAnswer](err)
		_, permanent := errors.AsType[poll.Permanent](err)
		if write && err != nil && !answer && !permanent && !client.FromNode(err) && (sent || p.e.choice(step).Sent) && ctx.Err() == nil {
			return poll.Later{After: p.e.poll(), Err: err}
		}
		return err
	case s.On.Each != "":
		// A gate does not pass while the run could not read some node of the cluster. Each attempt
		// reads such nodes again, and the gate is retried until this succeeds.
		if gate {
			p.e.readUnread(ctx)
		}
		names, err := p.matching(s.On.Each, target)
		if err != nil {
			return poll.Permanent{Err: err}
		}
		err = p.each(ctx, x, names, max(s.MaxParallel, 1), !gate, call)
		if _, permanent := errors.AsType[poll.Permanent](err); permanent || !gate {
			return err
		}
		if unread := p.e.unread(); len(unread) > 0 {
			return errors.Join(err, fmt.Errorf("%s: %s does not pass on a node the run could not read: %s", target, s.Hook, strs.And(unread)))
		}
		return err
	}
	return x.Call(ctx, target, func(conn *client.Conn) error { return call(ctx, target, conn) })
}

// disruption reports whether the step's disruptive condition holds for target, and the reason. If
// the reason evaluates to an empty string, it returns a default one with the gate's name.
func (p *descriptorPolicy) disruption(s orchestration.Step, target string) (bool, string, error) {
	vars, err := p.stepVars(target, target)
	if err != nil {
		return false, "", err
	}
	holds, err := p.c.Bool(orchestration.PlaceStep, s.Disruptive.When, vars)
	if err != nil || !holds {
		return false, "", err
	}
	v, err := p.c.Eval(orchestration.PlaceStep, s.Disruptive.Reason, vars)
	if err != nil {
		return false, "", err
	}
	return true, cmp.Or(fmt.Sprint(v), "the gate "+s.Hook+" disrupts the cluster"), nil
}

// matching returns the names of the cluster's nodes for which expr, the on of a step, holds for the
// given target.
func (p *descriptorPolicy) matching(expr, target string) ([]string, error) {
	var names []string
	for _, name := range p.clusterNodes() {
		vars, err := p.stepVars(name, target)
		if err != nil {
			return nil, err
		}
		ok, err := p.c.Bool(orchestration.PlaceStep, expr, vars)
		if err != nil {
			return nil, fmt.Errorf("%s: on %q: %w", name, expr, err)
		}
		if ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// each runs call on every node of names, at most parallel at once. With stopAtDenial, used for
// actions, no batch starts after one that returned a permanent error.
//
// If several nodes return errors, a permanent error takes precedence, then any other error, then a
// retry with the longest requested delay. Without stopAtDenial, used for gates, an ordinary error
// also waits for that delay.
func (p *descriptorPolicy) each(ctx context.Context, x Exec, names []string, parallel int, stopAtDenial bool, call func(ctx context.Context, node string, conn *client.Conn) error) error {
	errs := make([]error, len(names))
	for i, batch := 0, names; len(batch) > 0; i += parallel {
		n := min(parallel, len(batch))
		var wg sync.WaitGroup
		for j, name := range batch[:n] {
			wg.Go(func() {
				errs[i+j] = x.Call(ctx, name, func(conn *client.Conn) error { return call(ctx, name, conn) })
			})
		}
		wg.Wait()
		batch = batch[n:]
		if stopAtDenial && slices.ContainsFunc(errs[i:i+n], func(err error) bool {
			_, denied := errors.AsType[poll.Permanent](err)
			return denied
		}) {
			break
		}
	}
	var plain error
	var later *poll.Later
	for _, err := range errs {
		if err == nil {
			continue
		}
		if _, ok := errors.AsType[poll.Permanent](err); ok {
			return err
		}
		if l, ok := errors.AsType[poll.Later](err); ok {
			if later == nil || l.After > later.After {
				later = &l
			}
			continue
		}
		if plain == nil {
			plain = err
		}
	}
	switch {
	// If one node denied a gate and another asked for a delay, ask again only after that delay.
	case plain != nil && later != nil && !stopAtDenial:
		return poll.Later{After: later.After, Err: plain}
	case plain != nil:
		return plain
	case later != nil:
		return *later
	}
	return nil
}

// call calls the step's hook once on node, for target, and evaluates its answer.
func (p *descriptorPolicy) call(ctx context.Context, conn *client.Conn, ph Phase, gate bool, s orchestration.Step, step, node, target string) error {
	resp, err := p.run(client.Unbounded(ctx), conn, s, step, node, target)
	if err != nil {
		if _, args := errors.AsType[argsError](err); args {
			return poll.Permanent{Err: err}
		}
		// A hook that failed without an answer, or that was called wrongly, would fail the same way
		// again. The run therefore stops at this step, and --resume calls it again.
		if client.IsReason(err, reason.HookFailed) || client.IsReason(err, reason.HookArgs) {
			return poll.Permanent{Err: fmt.Errorf("%s on %s: %w", s.Hook, node, err)}
		}
		return err
	}
	kind := "action"
	if gate {
		kind = "gate"
	}
	word := answerWord(resp)
	denied := reasonOf(resp)
	done := resp.Result == hookv1.RunResponse_RESULT_DENIED && (slices.Contains(s.Done, denied) || slices.Contains(s.Done, resp.Reason.GetReason()))
	if done {
		word += " (done)"
	}
	p.say(step, node, fmt.Sprintf("%s: %s %s %s on %s: %s %q", target, ph, kind, s.Hook, node, word, resp.Message))
	switch {
	case resp.Result == hookv1.RunResponse_RESULT_OK, done:
		return nil
	case resp.Result == hookv1.RunResponse_RESULT_RETRY:
		after := resp.RetryAfter.AsDuration()
		if after <= 0 {
			after = p.e.poll()
		}
		return hookAnswer{poll.Later{After: after, Err: fmt.Errorf("%s on %s answered %s: %s", s.Hook, node, word, resp.Message)}, resp}
	case resp.Result == hookv1.RunResponse_RESULT_DENIED:
		err := fmt.Errorf("%s on %s denied it: %s: %s", s.Hook, node, denied, resp.Message)
		if gate {
			return hookAnswer{err, resp}
		}
		return hookAnswer{poll.Permanent{Err: err}, resp}
	}
	return poll.Permanent{Err: fmt.Errorf("%s on %s answered %s", s.Hook, node, resp.Result)}
}

// writes reports whether the hook has the write effect in the flavor's hook table.
func (p *descriptorPolicy) writes(hookName string) bool {
	if p.c.Bundle.Hooks == nil {
		return false
	}
	_, schema, ok := p.c.Bundle.Hooks.Hook(hookName)
	return ok && schema.GetEffect() == hookv1.HookSchema_EFFECT_WRITE
}

// run calls the hook of the step s once on node, for target, as the step's next attempt. The
// arguments are evaluated for the node. If this fails, the error is an argsError. ctx sets the
// call's time limit: a step's call has none, and that of a health look has the client's timeout.
func (p *descriptorPolicy) run(ctx context.Context, conn *client.Conn, s orchestration.Step, step, node, target string) (*hookv1.RunResponse, error) {
	in, err := p.args(s, node, target)
	if err != nil {
		return nil, argsError{err}
	}
	p.mu.Lock()
	p.attempts[step]++
	attempt := p.attempts[step]
	p.mu.Unlock()
	return hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{
		Hook: s.Hook, Cluster: p.e.Nodes.Cluster().Name(), Run: p.e.runID(), Step: step, Target: target, Args: in, Attempt: attempt,
	})
}

// argsError is the error of a step whose arguments cannot be evaluated.
type argsError struct{ error }

func (a argsError) Unwrap() error { return a.error }

// args evaluates the step's arguments for a call on node, for target.
func (p *descriptorPolicy) args(s orchestration.Step, node, target string) (*structpb.Struct, error) {
	vars, err := p.stepVars(node, target)
	if err != nil {
		return nil, err
	}
	args := map[string]any{}
	for name, expr := range s.Args {
		if args[name], err = p.c.Eval(orchestration.PlaceStep, expr, vars); err != nil {
			return nil, fmt.Errorf("%s: %s's argument %s: %w", target, s.Hook, name, err)
		}
	}
	in, err := structpb.NewStruct(args)
	if err != nil {
		return nil, fmt.Errorf("%s: %s's arguments: %w", target, s.Hook, err)
	}
	return in, nil
}

// hookAnswer is the error for a hook's answer, resp, that does not let the run continue. A call
// that did not reach its node returns another error, after which an on.anyOf step tries the next
// node.
type hookAnswer struct {
	error
	resp *hookv1.RunResponse
}

func (a hookAnswer) Unwrap() error { return a.error }

// say prints the line of a step's answer on node, unless it was also the last line printed for
// them.
func (p *descriptorPolicy) say(step, node, line string) {
	key := step + "\x00" + node
	p.mu.Lock()
	same := p.said[key] == line
	p.said[key] = line
	p.mu.Unlock()
	if !same {
		p.e.say("%s", line)
	}
}
