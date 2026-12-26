package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// deliverNode delivers the config to the node and reports whether it did. The node's config is read
// again first. A node that already runs the config gets nothing. If it is a coordinator in an
// ordered delivery, or its flavor has a descriptor, it is still checked as after a delivery. A
// rerun then continues once the node serves its cluster.
//
// Before a delivery, a coordinator in an ordered delivery is held, and a new config goes on trial.
// A node whose flavor has a descriptor passes its beforeDelivery phase before the delivery and its
// delivered gates after it. On trial, the gates are retried until the trial's deadline. Otherwise
// they are retried until the phase's timeout, and a failure stops the run before its next wave.
//
// The run settles before the first node it changes. A node that already runs the config does not
// count.
func (e *Engine) deliverNode(ctx context.Context, n *node) (bool, error) {
	coordinator := e.goesFirst(n)
	_, described := n.policy.(*descriptorPolicy)
	held := coordinator || described
	resume := false
	if n.runs != "" {
		var st *nodev1.StatusResponse
		if err := e.call(ctx, n.name, flavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
			return conn.Status(ctx, &nodev1.StatusRequest{})
		})); err != nil {
			return false, err
		}
		n.runs = st.GetConfigVersion()
		resume = n.runs == n.version && unfinished(st.GetConfigActivation(), n.version)
	}
	// With a refresh, a node that already runs the config still gets a delivery.
	refresh := !resume && n.runs != "" && n.runs == n.version && n.refresh
	if resume || refresh {
		// Deliver for good, because a node only accepts a trial of a config that changes something.
		// The delivery may still restart the node's services, so a coordinator is held first.
		if err := e.change(ctx); err != nil {
			return false, err
		}
		if resume {
			e.say("%s runs config %s, but its activation did not finish; delivering it again", n.name, n.version)
		} else {
			e.say("%s runs config %s, but gets a delivery all the same; delivering it for good", n.name, n.version)
		}
		if held {
			if err := e.holdAt(ctx, n, BeforeDelivery); err != nil {
				return false, err
			}
		}
		if err := e.deliver(ctx, n, 0, true); err != nil {
			return true, err
		}
		return true, e.waitRunning(ctx, n, coordinator, described)
	}
	if n.runs != "" && n.runs == n.version {
		e.say("%s runs config %s already", n.name, n.version)
		// An earlier run may have stopped after the delivery, for example at the delivered gates.
		// Pass them before going on.
		return false, e.waitRunning(ctx, n, coordinator, described)
	}
	// The run settles before the first node it changes.
	if err := e.change(ctx); err != nil {
		return false, err
	}
	if held {
		if err := e.holdAt(ctx, n, BeforeDelivery); err != nil {
			return false, err
		}
	}
	try := e.req.Try
	if (coordinator || e.req.Until == UntilDeliver) && try == 0 {
		try = RolloutTrial
	}
	if err := e.deliver(ctx, n, try, e.req.NoConfirm || e.req.Until == UntilDeliver); err != nil || try > 0 || !described {
		return true, err
	}
	// A trial's confirmation already waited for the delivered gates. A delivery for good runs them
	// now.
	return true, e.waitDelivered(ctx, n.name, e.deliveredUntil(n), nil)
}

// waitRunning waits for the delivered gates of a node that runs the config for good. A node whose
// flavor has a descriptor has until the phase's timeout, and any other coordinator has
// RolloutTrial. It does not wait for other nodes.
func (e *Engine) waitRunning(ctx context.Context, n *node, coordinator, described bool) error {
	switch {
	case described:
		return e.waitDelivered(ctx, n.name, e.deliveredUntil(n), nil)
	case coordinator:
		return e.waitDelivered(ctx, n.name, time.Now().Add(RolloutTrial), nil)
	}
	return nil
}

// deliveryActions runs the node's delivered actions if a delivery of the run still needs them. It
// does nothing while the config is on trial.
//
// Once they ended, with success or not, the record's Releases increases. The next attempt or
// delivery then gets no stored results. After a stop it does not increase, so a resume gets the
// results of the actions that ran.
func (e *Engine) deliveryActions(ctx context.Context, n *node) error {
	e.mu.Lock()
	r := e.nodeRecord(n.name)
	due := r != nil && r.Unreleased && r.State != Trial
	e.mu.Unlock()
	if !due {
		return nil
	}
	err := e.phaseActions(ctx, n, Delivered, Releasing, "finish-delivery")
	e.mu.Lock()
	r.Unreleased = err != nil
	if ctx.Err() == nil {
		r.Releases++
	}
	e.mu.Unlock()
	return err
}

// finishDeliveries passes the delivered phase of the nodes that still need its actions. A resume
// calls it for a stage whose done holds by now and which it therefore skips.
func (e *Engine) finishDeliveries(ctx context.Context, names []string) error {
	for _, name := range names {
		n := e.nodes[name]
		if !e.nodeRecord(name).Unreleased {
			continue
		}
		err := e.waitDelivered(ctx, name, e.deliveredUntil(n), nil)
		if err == nil {
			err = e.deliveryActions(ctx, n)
		}
		if err != nil {
			e.markFailed(ctx, n, err)
			return err
		}
		if err := e.mark(ctx, n, Done, ""); err != nil {
			return err
		}
	}
	return nil
}

// deliveredUntil returns when to stop retrying the delivered gates of a node without a trial. This
// is after the phase's timeout, or else the run's GateWait.
func (e *Engine) deliveredUntil(n *node) time.Time {
	return time.Now().Add(cmp.Or(n.policy.Phase(Delivered).Timeout, e.gateWait()))
}

// unfinished reports whether a, the activation of the node's running config, stopped part way
// through for this version. Delivering that version for good resumes it.
func unfinished(a *nodev1.ConfigActivation, version string) bool {
	switch a.GetState() {
	case nodev1.ActivationState_ACTIVATION_STATE_FAILED, nodev1.ActivationState_ACTIVATION_STATE_INTERRUPTED:
		return a.GetTargetVersion() == version
	}
	return false
}

// deliver delivers the front end's config to the node. If try is not zero, the config goes on trial
// for that time. Unless noConfirm is set, the trial is confirmed over a new connection once the
// node serves with the config.
func (e *Engine) deliver(ctx context.Context, n *node, try time.Duration, noConfirm bool) (err error) {
	conn, err := e.Dial(ctx, n.name)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer func() { err = e.FrontEnd.Finish(ctx, n.name, err) }()
	req, d, err := e.FrontEnd.Delivery(ctx, conn, n.name, try)
	if err != nil {
		return err
	}
	// The run's deadline is set before the node's, so it comes first. An answer after it is
	// useless, because the node may already have rolled the config back.
	deadline := time.Now().Add(try)
	applyCtx := client.Unbounded(ctx)
	if try > 0 {
		req.Try = durationpb.New(try)
		var cancel context.CancelFunc
		applyCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		e.say("%s: delivering config %s on trial until %s", n.name, d.Version, deadline.UTC().Format(time.RFC3339))
	}
	// Record the version, so that a resume refuses another one. A run of one node needs this too,
	// because its plan did not read the version. The intermediate config of a stage is left out,
	// because it belongs to the plan.
	patched := len(e.Patches(n.name)) > 0
	e.mu.Lock()
	if e.rec != nil && !patched {
		if e.rec.Inputs.Documents == nil {
			e.rec.Inputs.Documents = map[string]string{}
		}
		if _, ok := e.rec.Inputs.Documents[n.name]; !ok {
			e.rec.Inputs.Documents[n.name] = d.Version
		}
	}
	e.mu.Unlock()
	if err := e.dispatch(ctx, n, Delivering, "ensure-delivered", &Expect{Version: d.Version}); err != nil {
		return err
	}
	// If the node says that it is busy, ask again for a while, at the interval it gives.
	resp, err := client.ApplyConfigWaiting(applyCtx, conn, req, func(why string, _ time.Duration) {
		e.say("%s: waiting: %s", n.name, why)
	})
	if _, fenced := Fenced(err); fenced {
		// The node refused the config, so nothing is on trial.
		e.noteFenced(err)
		return flavor.Named(n.name, err)
	}
	if err != nil {
		if try > 0 {
			return e.failedTrial(ctx, conn, n.name, d.Version, d.Running, deadline, err)
		}
		return flavor.Named(n.name, err)
	}
	e.FrontEnd.Applied(n.name, resp)
	if try == 0 {
		e.say("%s runs config %s", n.name, d.Version)
		e.writeSecond(n.name, resp, "")
		return nil
	}
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		r.State, r.Step, r.Trial = Trial, "delivered", &TrialRecord{Version: d.Version, Previous: d.Running, Deadline: deadline.UTC()}
	}
	e.mu.Unlock()
	if err := e.save(ctx); err != nil {
		e.warn("%s: %v", n.name, err)
	}
	e.say("%s runs config %s on trial; it rolls back to config %s by itself unless confirmed within %v", n.name, d.Version, d.Running, try)
	e.writeSecond(n.name, resp, " once the trial is confirmed")
	if noConfirm {
		e.say("%s", EndTrialHint(n.name))
		return nil
	}
	// The connection used for the delivery may survive the config change, as established
	// connections do through a firewall. Only a new connection proves that the node can be reached.
	conn.Close()
	return e.ConfirmTrial(ctx, n.name, d.Version, d.Running, deadline, false)
}

// failedTrial explains a failed delivery of config version on trial, which would replace previous
// until deadline. The engine never confirms such a config. If the node still has the trial, the
// error names the commands that end it. If no answer came, the node may have applied the config, so
// failedTrial waits for the node to roll it back. The status is read on conn, or on a new
// connection if conn fails.
func (e *Engine) failedTrial(ctx context.Context, conn *client.Conn, name, version, previous string, deadline time.Time, err error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%w; %s may run config %s on trial until %s; %s", err, name, version, deadline.UTC().Format(time.RFC3339), EndTrialHint(name))
	case !client.FromNode(err):
		conn.Close()
		return e.trialRolledBack(ctx, name, version, previous, deadline, fmt.Errorf("%s: config %s was not confirmed within its trial: the answer to its delivery did not come: %w", name, version, err))
	}
	err = flavor.Named(name, err)
	st, serr := conn.Status(ctx, &nodev1.StatusRequest{})
	if serr != nil {
		if c, derr := e.Dial(ctx, name); derr == nil {
			st, serr = c.Status(ctx, &nodev1.StatusRequest{})
			c.Close()
		}
	}
	if serr == nil && st.Trial.GetVersion() == version {
		return fmt.Errorf("%w; %s", err, EndTrialHint(name))
	}
	return err
}

// writeSecond prints that a delivery also wrote a staged or pending config on the node called name.
// when is appended to the text, for example " once the trial is confirmed" if this has not happened
// yet.
func (e *Engine) writeSecond(name string, resp *nodev1.ApplyConfigResponse, when string) {
	if s := resp.GetStaged(); s != nil {
		e.say("%s boots config %s with its staged image too%s", name, s.GetVersion(), when)
	}
	if p := resp.GetPending(); p != nil {
		e.say("%s holds config %s pending%s, unchecked, in place of its pending config; the next upgrade checks it against its image", name, p.GetVersion(), when)
	}
}

// EndTrialHint returns the commands that end the node's open trial.
func EndTrialHint(name string) string {
	return fmt.Sprintf("chalkctl config confirm %s keeps it; chalkctl config rollback %s rolls it back now", name, name)
}

// ConfirmTrial confirms the trial of config version on the node called name. Without a
// confirmation, the node rolls back to previous. Each attempt uses a new connection, which proves
// that a client can still reach the node. The node only confirms once it is healthy. Each attempt
// is dispatched first.
//
// The attempts end at deadline. This is the run's own estimate and falls before the node's
// deadline. The node then rolls back by itself, and ConfirmTrial waits for that. An answer that
// will not change on a retry ends the attempts at once.
//
// late means that the deadline has passed but the node still accepts a confirmation. The attempts
// then end after TrialEnd, and nothing is rolled back if they fail.
func (e *Engine) ConfirmTrial(ctx context.Context, name, version, previous string, deadline time.Time, late bool) error {
	until := deadline
	if late {
		until = time.Now().Add(e.trialEnd())
	}
	// First the flavor's delivered gates must find that the node serves its cluster with the
	// config. For a control plane, for example, the components must run the images in the config.
	// If the gates do not pass, roll the config back now, as the node would at the deadline.
	if err := e.waitDelivered(ctx, name, until, e.VerifyTrial); err != nil {
		failure := &flavor.NodeError{Node: name, Err: fmt.Errorf("config %s was not confirmed within its trial: %w", version, flavor.Unnamed(name, err))}
		switch {
		case ctx.Err() != nil:
			return &flavor.NodeError{Node: name, Err: fmt.Errorf("%w; %s runs config %s on trial; %s", err, name, version, EndTrialHint(name)), Named: true}
		case late:
			return failure
		}
		return e.rollbackTrial(ctx, name, version, previous, deadline, failure)
	}
	e.say("%s: waiting for a new connection and the node's health to confirm config %s", name, version)
	var (
		last     error
		warnings []string
	)
	permanent := false
	err := poll.Until(ctx, "", time.Until(until), e.poll(), func(ctx context.Context) error {
		if err := e.dispatch(ctx, e.runNode(name), Confirming, "ensure-confirmed", &Expect{Version: version}); err != nil {
			if ctx.Err() != nil {
				return err
			}
			permanent = true
			return poll.Permanent{Err: err}
		}
		var err error
		warnings, err = e.confirmOnce(ctx, name, version, time.Until(until))
		if err != nil && (last == nil || !cutShort(err)) {
			last = err
		}
		switch connect.CodeOf(err) {
		// UNAVAILABLE can pass: the node is unhealthy or not reached, or the trial changed during
		// its health check. The other codes cannot. FAILED_PRECONDITION includes a trial record
		// that the node cannot read, which only a rollback removes. INTERNAL is a failure that a
		// retry does not fix.
		case connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodePermissionDenied, connect.CodeUnauthenticated, connect.CodeInternal:
			permanent = true
			return poll.Permanent{Err: err}
		}
		return err
	})
	switch {
	case err == nil:
		e.say("%s keeps config %s: the trial is confirmed", name, version)
		for _, w := range warnings {
			e.warn("%s: %s", name, w)
		}
		return nil
	// The run was interrupted, so it leaves the trial open.
	case ctx.Err() != nil && late:
		return &flavor.NodeError{Node: name, Err: fmt.Errorf("%w; %s runs config %s on trial; %s", err, name, version, EndTrialHint(name)), Named: true}
	case ctx.Err() != nil:
		return &flavor.NodeError{Node: name, Err: fmt.Errorf("%w; %s runs config %s on trial until %s; %s", err, name, version, deadline.UTC().Format(time.RFC3339), EndTrialHint(name)), Named: true}
	}
	failure := &flavor.NodeError{Node: name, Err: fmt.Errorf("config %s was not confirmed within its trial: %w", version, cmp.Or(last, err))}
	switch {
	// If the node cannot read the trial record, its error already names the remedy. Neither the
	// deadline nor a confirmation changes that.
	case late, unreadableTrial(cmp.Or(last, err)):
		return failure
	case permanent:
		return fmt.Errorf("%w; it rolls back at %s unless confirmed; %s", failure, deadline.UTC().Format(time.RFC3339), EndTrialHint(name))
	}
	return e.trialRolledBack(ctx, name, version, previous, deadline, failure)
}

// unreadableTrial reports whether the node refused because it cannot read the trial's record.
func unreadableTrial(err error) bool {
	return client.IsReason(err, reason.TrialRecordUnreadable)
}

// confirmOnce asks the node once to confirm the trial, over a new connection and for at most
// timeout. It returns the warnings of a successful confirmation. They list what the trial had held
// back and the node then could not write: its staged image's slot or its pending config.
func (e *Engine) confirmOnce(ctx context.Context, name, version string, timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := e.Dial(ctx, name)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	resp, err := conn.ConfirmConfig(ctx, &nodev1.ConfirmConfigRequest{Version: version})
	if err != nil {
		e.noteFenced(err)
		return nil, err
	}
	return resp.Warnings, nil
}

// trialRolledBack waits for the node to end a trial that the run could not confirm. It uses new
// connections and waits until TrialEnd after the deadline. It prints how the trial ended and
// returns failure. If the node kept the config, for example because the answer to a confirmation
// came too late, the trial counts as confirmed and the result is nil. If the trial record cannot be
// read, the error names the rollback that removes it.
func (e *Engine) trialRolledBack(ctx context.Context, name, version, previous string, deadline time.Time, failure error) error {
	until := deadline.Add(e.trialEnd())
	var st *nodev1.StatusResponse
	unreadable := ""
	err := poll.Until(ctx, "", time.Until(until), e.poll(), func(ctx context.Context) error {
		ctx, cancel := context.WithDeadline(ctx, until)
		defer cancel()
		conn, err := e.Dial(ctx, name)
		if err != nil {
			return err
		}
		defer conn.Close()
		resp, err := conn.Status(ctx, &nodev1.StatusRequest{})
		if err != nil {
			return err
		}
		// A trial record that the node cannot read shows neither a confirmation nor a rollback. It
		// blocks every change until a rollback removes it.
		if e := resp.TrialError; e != "" {
			unreadable = e
			return nil
		}
		if tr := resp.Trial; tr != nil {
			if tr.Error != "" {
				return fmt.Errorf("its trial of config %s is still open: an attempt to roll the config back failed: %s", tr.Version, tr.Error)
			}
			return fmt.Errorf("its trial of config %s is still open", tr.Version)
		}
		st = resp
		return nil
	})
	switch {
	// The run was interrupted, so it leaves the trial open.
	case ctx.Err() != nil:
		return fmt.Errorf("%w; %s may run config %s on trial until %s; %s", failure, name, version, deadline.UTC().Format(time.RFC3339), EndTrialHint(name))
	case err != nil:
		return fmt.Errorf("%w; the node did not answer after the deadline either: %v; chalkctl status %s shows where it stands", failure, err, name)
	case unreadable != "":
		return fmt.Errorf("%w; the record of its trial cannot be read: %s; chalkctl config rollback %s restores the previous config", failure, unreadable, name)
	case st.ConfigVersion == version:
		e.say("%s keeps config %s: the trial is confirmed", name, version)
		return nil
	case st.ConfigVersion == previous && time.Now().Before(deadline):
		e.say("%s runs config %s from before the trial", name, previous)
		return &TrialRolledBackError{Err: failure}
	case st.ConfigVersion == previous:
		e.say("%s rolled back to config %s at the trial's deadline", name, previous)
		return &TrialRolledBackError{Err: failure}
	default:
		e.say("%s runs config %s", name, cmp.Or(st.ConfigVersion, "none"))
	}
	return failure
}

// rollbackTrial rolls the config on trial back to previous now, because of failure, and does not
// wait for the trial's deadline. The rollback is dispatched first. If it fails, rollbackTrial waits
// for the node to roll back by itself, using trialRolledBack.
func (e *Engine) rollbackTrial(ctx context.Context, name, version, previous string, deadline time.Time, failure error) error {
	err := e.dispatch(ctx, e.runNode(name), Trial, "rollback-trial", &Expect{Version: previous})
	if err == nil {
		// The rollback is only useful while the run would wait for the node's own rollback, so it
		// has the same limit.
		rctx, cancel := context.WithDeadline(ctx, deadline.Add(e.trialEnd()))
		defer cancel()
		err = e.call(rctx, name, func(conn *client.Conn) error {
			_, err := conn.RollbackConfig(client.Unbounded(rctx), &nodev1.RollbackConfigRequest{Version: previous})
			return err
		})
	}
	if _, fenced := Fenced(err); fenced {
		// The newer executor now owns the node and its trial.
		return err
	}
	if err != nil {
		// The node refuses the rollback if it has already ended the trial itself, for example at
		// its deadline, which is close to the run's. trialRolledBack then finds that the trial has
		// ended and reports how.
		if !e.trialEnded(ctx, name, version, deadline) {
			e.warn("rolling config %s back failed: %v; waiting for the trial's deadline", version, err)
		}
		return e.trialRolledBack(ctx, name, version, previous, deadline, failure)
	}
	e.say("%s runs config %s again: config %s was rolled back", name, previous, version)
	return &TrialRolledBackError{Err: failure}
}

// trialEnded reports whether the node no longer has the trial of config version. It asks once, over
// a new connection, until TrialEnd after the deadline at the latest.
func (e *Engine) trialEnded(ctx context.Context, name, version string, deadline time.Time) bool {
	ctx, cancel := context.WithDeadline(ctx, deadline.Add(e.trialEnd()))
	defer cancel()
	var st *nodev1.StatusResponse
	err := e.call(ctx, name, func(conn *client.Conn) error {
		var err error
		st, err = conn.Status(ctx, &nodev1.StatusRequest{})
		return err
	})
	return err == nil && st.TrialError == "" && st.Trial.GetVersion() != version
}

// TrialRolledBackError is the error of a delivery whose trial was not confirmed and was rolled
// back, by the node or by the run. The node runs its previous config again. If all errors of a run
// are of this kind, the run is RolledBack and there is nothing to resume.
type TrialRolledBackError struct{ Err error }

func (e *TrialRolledBackError) Error() string { return e.Err.Error() }
func (e *TrialRolledBackError) Unwrap() error { return e.Err }

// waitDelivered waits until until for the delivered gates of the node's flavor. They pass once the
// node serves its cluster with its config. Each attempt reads the node's flavor again over a new
// connection, because the config may restart the node's network.
// An extra trial check belongs here, before dispatch checks the lease. Once the node
// may have confirmed, retrying ConfirmConfig must not require a still-open trial.
func (e *Engine) waitDelivered(ctx context.Context, name string, until time.Time, check func(context.Context, *client.Conn, string) error) error {
	if e.policies == nil {
		e.buildPolicies()
	}
	if n := e.nodes[name]; n != nil {
		e.expectFrom(n, Delivered)
	}
	said := false
	var last error
	err := poll.Until(ctx, "", time.Until(until), e.poll(), func(ctx context.Context) error {
		// Each attempt ends with the wait. A flavor's service that does not answer therefore cannot
		// extend the trial past its deadline.
		ctx, cancel := context.WithDeadline(ctx, until)
		defer cancel()
		var fl string
		err := e.call(ctx, name, func(conn *client.Conn) error {
			info, err := conn.Info(ctx, &nodev1.InfoRequest{})
			fl = info.GetFlavor()
			return err
		})
		var n *node
		if err == nil {
			n, err = e.deliveredNode(ctx, name, fl)
		}
		if err == nil {
			err = e.delivered(ctx, n, &said)
		}
		if err == nil && check != nil {
			err = e.call(ctx, name, func(conn *client.Conn) error {
				return check(ctx, conn, name)
			})
		}
		if err != nil && (last == nil || !cutShort(err)) {
			last = err
		}
		return err
	})
	if err != nil && ctx.Err() == nil {
		return cmp.Or(last, err)
	}
	return err
}

// cutShort reports whether err only says that the deadline ended an attempt, either in the node's
// answer or as the client's own context error. The error of the attempt before is then more useful.
func cutShort(err error) bool {
	return connect.CodeOf(err) == connect.CodeDeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
}

// deliveredNode returns the node called name, of the flavor fl, for its delivered gates. The node
// has the role that the plan read. If the plan read none, the role comes from the descriptor, or
// from the flavor if a gate depends on it.
func (e *Engine) deliveredNode(ctx context.Context, name, fl string) (*node, error) {
	// A confirmation without a plan follows the descriptor that the node runs.
	if e.policies[fl] == nil && e.req.Kind == "" && fl != "" {
		if err := e.followRunning(ctx, name, fl); err != nil {
			return nil, err
		}
	}
	n := &node{name: name, flavor: fl, policy: e.policies[fl]}
	if n.policy == nil {
		return n, nil
	}
	// A descriptor's role and gates depend on the node with its new config, so read it again on
	// each attempt.
	d, described := n.policy.(*descriptorPolicy)
	if described {
		if _, err := e.Observe(ctx, name, true); err != nil {
			return nil, err
		}
	}
	if planned := e.nodes[name]; planned != nil && planned.flavor == fl && planned.policy != nil {
		n.role = planned.role
		return n, nil
	}
	if described {
		role, err := d.role(name)
		n.role = role
		return n, err
	}
	if !slices.ContainsFunc(n.policy.Phase(Delivered).Gates, func(h Hook) bool { return h.When != nil || h.Applies != nil }) {
		return n, nil
	}
	err := e.call(ctx, name, func(conn *client.Conn) error {
		var err error
		n.role, _, err = e.readRole(ctx, conn, fl)
		return err
	})
	return n, err
}

// followRunning makes a confirmation without a plan follow the descriptor of the image that the
// node called name runs. It covers every node of the cluster, like the run that delivered the
// config. It does nothing if the image has no descriptor.
func (e *Engine) followRunning(ctx context.Context, name, fl string) error {
	o, err := e.Observe(ctx, name, true)
	if err != nil || o.Bundle == nil || o.Bundle.Descriptor == nil {
		return err
	}
	c, err := e.compiled(o.Bundle)
	if err != nil {
		return err
	}
	if len(c.Bundle.Descriptor.Flags) > 0 && e.flagsOf == "" {
		e.say("%s: no run record names its trial; the %s descriptor's flags take their defaults", name, fl)
	}
	e.policies[fl] = newDescriptorPolicy(e, fl, c)
	e.req.All = e.Nodes.Cluster().NodeNames()
	return e.observeAll(ctx)
}

// ConfirmFlags sets the descriptor flags for a confirmation without a plan. set are the flags that
// the run called run had when it delivered the trial, as returned by TrialFlags. Without this call,
// the flags have their defaults.
func (e *Engine) ConfirmFlags(run string, set Options) {
	e.flagsOf, e.req.Set = run, set
}

// TrialFlags returns the descriptor flags of the run of rec, which delivered the trial tr to the
// node called name. It returns false if rec does not belong to the run that left this trial.
func TrialFlags(rec *Record, name string, tr *nodev1.ConfigTrial) (Options, bool) {
	if trialNode(rec, name, tr) == nil {
		return nil, false
	}
	return rec.Inputs.Set, true
}

// trialNode returns the record of the node called name if rec's run left the trial tr on it, and
// nil otherwise. The record must have the same config on trial and, if it recorded one, the same
// previous config.
func trialNode(rec *Record, name string, tr *nodev1.ConfigTrial) *NodeRecord {
	if rec == nil {
		return nil
	}
	nr := resumedNode(rec, name)
	if nr == nil || runTrial(nr) != tr.GetVersion() || nr.Trial != nil && nr.Trial.Previous != tr.GetPreviousVersion() {
		return nil
	}
	return nr
}

// EndTrial records in rec how the trial tr on the node called name ended after its run had left it
// open. config confirm and config rollback use it. If confirmed, the node is Done. If rolled back,
// it is Pending, as before the delivery, and a run that had succeeded with the trial open becomes
// RolledBack. EndTrial reports whether rec was changed, which is only the case if it belongs to the
// run that left the trial.
func EndTrial(rec *Record, name string, tr *nodev1.ConfigTrial, confirmed bool) bool {
	nr := trialNode(rec, name, tr)
	if nr == nil || nr.State == Done {
		return false
	}
	nr.Step = ""
	if confirmed {
		nr.State, nr.Error = Done, ""
	} else {
		nr.State, nr.Trial, nr.Expect = Pending, nil, nil
		if rec.State == Succeeded {
			rec.State = RolledBack
		}
	}
	rec.Updated = time.Now().UTC()
	return true
}

// delivered runs the delivered gates of the node's policy that apply to its role. It prints once
// that the run waits for them, and uses said to remember that.
func (e *Engine) delivered(ctx context.Context, n *node, said *bool) error {
	if n.policy == nil || len(n.policy.Phase(Delivered).Gates) == 0 {
		return nil
	}
	if !*said {
		e.say("%s: waiting for %s to serve with the config", n.name, n.flavor)
		*said = true
	}
	for _, h := range n.policy.Phase(Delivered).Gates {
		if ok, err := e.applies(ctx, n, Delivered, h); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		if err := h.Run(ctx, e.execFor(n, Delivered, h), n.name); err != nil {
			return err
		}
	}
	return nil
}
