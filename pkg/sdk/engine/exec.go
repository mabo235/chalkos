package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// exec is the Exec of a node's hook or of a constraint. step identifies the hook in the record's
// pinned choices and in the result keys of its calls, for example
// "upgrade/cp3/beforeReboot/etcd-quorum".
type exec struct {
	e      *Engine
	flavor string
	step   string
}

// execFor returns the Exec for the node's hook h in phase p.
//
// chalkd stores a write hook's result by run and step. If a node is held a second time in the same
// run, for example by a resume after its release, the hooks must run again. From the second hold
// on, the step therefore contains the number of the hold, as in
// "upgrade/cp3/h2/beforeReboot/etcd-quorum". This covers the phases of the hold and its release. A
// resume of a hold that is still open keeps the number and so gets the stored results.
//
// A plan can have a node in several stages, and each must run its hooks. If the node's steps
// started in a later stage than the first, the step therefore contains the number of that stage, as
// in "upgrade/cp3/s2/beforeReboot/etcd-quorum".
//
// Once the actions after a delivery ended, a further attempt or delivery must run its hooks again.
// The steps of both delivery phases then contain its number, as in
// "deliver/cp3/d2/delivered/release".
func (e *Engine) execFor(n *node, p Phase, h Hook) exec {
	step := string(e.req.Kind) + "/" + n.name + "/"
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		if r.Stage > 1 {
			step += fmt.Sprintf("s%d/", r.Stage)
		}
		if r.Holds > 1 {
			step += fmt.Sprintf("h%d/", r.Holds)
		}
		if r.Releases > 0 && (p == BeforeDelivery || p == Delivered) {
			step += fmt.Sprintf("d%d/", r.Releases+1)
		}
	}
	e.mu.Unlock()
	return exec{e: e, flavor: n.flavor, step: step + string(p) + "/" + cmp.Or(h.Step, h.Name)}
}

func (x exec) Say(format string, args ...any) { x.e.say(format, args...) }
func (x exec) Poll() time.Duration            { return x.e.poll() }
func (x exec) Cluster() flavor.Cluster        { return x.e.Nodes.Cluster() }
func (x exec) Option(name string) string      { return x.e.req.Options[x.flavor][name] }

// Call calls fn on node if the run may still send something. This is checked because a hook's call
// may change the node.
func (x exec) Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error {
	if err := x.e.allowed(ctx); err != nil {
		return err
	}
	return x.e.call(ctx, node, fn)
}

func (x exec) Via(ctx context.Context, prefer string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	names := slices.Clone(x.e.coordinators)
	if i := slices.Index(names, prefer); i > 0 {
		names = append([]string{prefer}, slices.Delete(names, i, i+1)...)
	}
	if len(names) == 0 {
		return "", ErrNoCoordinator
	}
	return x.e.viaNodes(ctx, x.step, false, names, next, func(_ string, conn *client.Conn) error { return fn(conn) })
}

// viaNodes calls fn on the first of names that answers. It tries the node that the run pinned for
// step first, then the others in order. It moves on to the next node only after an error that next
// accepts.
//
// Before each call it pins the node in the record. For a write, the pin says that the call was
// sent, so after a crash the record shows that the call may have reached the node. If the call was
// never sent, this is taken back.
//
// It stops asking nodes once the run may not send anything more, once a choice cannot be saved, and
// after a refusal because of a newer fence.
func (e *Engine) viaNodes(ctx context.Context, step string, write bool, names []string, next func(error) bool, fn func(name string, conn *client.Conn) error) (string, error) {
	names = slices.Clone(names)
	if pinned := e.pinned(step); pinned != "" {
		if i := slices.Index(names, pinned); i > 0 {
			names = append([]string{pinned}, slices.Delete(names, i, i+1)...)
		}
	}
	var refused error
	var tried string
	return flavor.ViaFirst(ctx, func(ctx context.Context, name string, fn func(*client.Conn) error) error {
		if refused = e.allowed(ctx); refused != nil {
			return refused
		}
		before := e.choice(step)
		if refused = e.pin(ctx, step, name, write); refused != nil {
			return refused
		}
		// The lease may have lapsed while the pin was saved.
		if refused = e.allowed(ctx); refused != nil {
			return refused
		}
		tried = name
		err := e.call(ctx, name, fn)
		// If a write was never sent, take back the mark that it was, unless an earlier call may
		// have reached the node.
		if write && client.NotSent(err) && !(before.Node == name && before.Sent) {
			// If the pin cannot be taken back, stop here, because no other node may run the step.
			if serr := e.pin(ctx, step, name, false); serr != nil && ctx.Err() == nil {
				refused = serr
				return errors.Join(err, serr)
			}
		}
		return err
	}, names, func(err error) bool {
		_, fenced := Fenced(err)
		return refused == nil && !fenced && next(err)
	}, func(conn *client.Conn) error { return fn(tried, conn) })
}

func (x exec) Each(ctx context.Context, names []string, fn func(ctx context.Context, conn *client.Conn) (any, error)) []NodeResult {
	if names == nil {
		names = x.e.req.All
	}
	var all []NodeResult
	for _, name := range names {
		var r *NodeResult
		err := x.e.call(ctx, name, func(conn *client.Conn) error {
			info, err := conn.Info(ctx, &nodev1.InfoRequest{})
			if err != nil {
				return err
			}
			if info.GetFlavor() == x.flavor {
				// The callback may change the node, so a started run calls it only while its lease
				// holds. A plan reads the nodes before the run has a lease.
				if x.e.started() {
					if err := x.e.allowed(ctx); err != nil {
						r = &NodeResult{Node: name, Err: err}
						return nil
					}
				}
				v, err := fn(ctx, conn)
				// A refusal because of a newer fence ends the run here too.
				x.e.noteFenced(err)
				r = &NodeResult{Node: name, Value: v, Err: err}
			}
			return nil
		})
		switch {
		case err != nil:
			all = append(all, NodeResult{Node: name, Err: err})
		case r != nil:
			all = append(all, *r)
		}
	}
	return all
}

// pinned returns the node that the run pinned for the hook step, or "".
func (e *Engine) pinned(step string) string { return e.choice(step).Node }

// choice returns the run's choice for the hook step, or the zero Choice if there is none.
func (e *Engine) choice(step string) Choice {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec == nil {
		return Choice{}
	}
	for _, c := range e.rec.Choices {
		if c.Step == step {
			return c
		}
	}
	return Choice{}
}

// pin records, before the call, which node the hook step uses, and saves the record. sent says
// whether a call may have reached that node.
func (e *Engine) pin(ctx context.Context, step, node string, sent bool) error {
	e.mu.Lock()
	if e.rec == nil {
		e.mu.Unlock()
		return nil
	}
	c := Choice{Step: step, Node: node, Sent: sent}
	i := slices.IndexFunc(e.rec.Choices, func(c Choice) bool { return c.Step == step })
	var before *Choice
	if i >= 0 {
		before = &Choice{}
		*before = e.rec.Choices[i]
	}
	switch {
	case i < 0:
		e.rec.Choices = append(e.rec.Choices, c)
	case e.rec.Choices[i] == c:
		e.mu.Unlock()
		return nil
	default:
		e.rec.Choices[i] = c
	}
	e.mu.Unlock()
	// If the record cannot be saved, undo the choice, so that the next try saves it again.
	if err := e.save(ctx); err != nil {
		e.mu.Lock()
		i := slices.IndexFunc(e.rec.Choices, func(c Choice) bool { return c.Step == step })
		switch {
		case i >= 0 && before != nil:
			e.rec.Choices[i] = *before
		case i >= 0:
			e.rec.Choices = slices.Delete(e.rec.Choices, i, i+1)
		}
		e.mu.Unlock()
		return err
	}
	return nil
}

// constraintExec returns the Exec for a policy's constraints.
func (e *Engine) constraintExec(p Policy) exec {
	return exec{e: e, flavor: p.Flavor(), step: string(e.req.Kind) + "/constraints/" + p.Flavor()}
}
