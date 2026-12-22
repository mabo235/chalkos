package rotation_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation/rotationtest"
)

// newLab serves plain nodes with fresh secrets. It also returns a store of the secrets and a driver
// that dials the nodes itself.
func newLab(t *testing.T, names ...string) (*rotationtest.Cluster, *rotationtest.Store, *rotation.Driver) {
	t.Helper()
	s := secretstest.Cluster(t, "lab", time.Now())
	var specs []rotationtest.Spec
	for _, name := range names {
		specs = append(specs, rotationtest.Spec{Name: name})
	}
	return rotationtest.New(t, s, specs), rotationtest.NewStore(t, s), &rotation.Driver{Client: "rotation-test"}
}

var beginCA = rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetCA}, Begin: true}

// clusterCAs counts the cluster CAs a node trusts.
func clusterCAs(n *rotationtest.Node) int {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	fps, _ := pki.Fingerprints(n.Cert.ClusterCA())
	return len(fps)
}

// setDown makes a node refuse every call, or answer again.
func setDown(n *rotationtest.Node, down bool) {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	n.Down = down
}

// sayInto appends the driver's lines to said.
func sayInto(d *rotation.Driver, said *[]string) {
	d.Say = func(format string, args ...any) { *said = append(*said, fmt.Sprintf(format, args...)) }
}

// stepUntil steps until done returns true for the Progress. It fails after a few steps.
func stepUntil(t *testing.T, d *rotation.Driver, store rotation.Store, nodes []rotation.Node, req rotation.Request, done func(rotation.Progress) bool) rotation.Progress {
	t.Helper()
	for range 20 {
		p, err := d.Step(t.Context(), store, nodes, req)
		if err != nil {
			t.Fatal(err)
		}
		if done(p) {
			return p
		}
	}
	t.Fatal("the rotation did not get there in 20 steps")
	return rotation.Progress{}
}

// Each Step saves at most one transition, and Progress says which. With FinishNow, a rotation runs
// through all transitions, one per call.
func TestStepSavesOneTransitionPerCall(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	req := beginCA
	req.FinishNow = true
	var saved []rotation.Transition
	stepUntil(t, d, store, c.RotationNodes("a", "b"), req, func(p rotation.Progress) bool {
		if p.Saved != rotation.TransitionNone {
			saved = append(saved, p.Saved)
		}
		if got := store.Transitions(); !slices.Equal(got, saved) {
			t.Fatalf("the store saved %v, the Steps said %v", got, saved)
		}
		return p.Finished != nil
	})
	want := []rotation.Transition{rotation.TransitionBegin, rotation.TransitionApplied, rotation.TransitionSwitch, rotation.TransitionApplied,
		rotation.TransitionRefresh, rotation.TransitionApplied, rotation.TransitionFinish, rotation.TransitionApplied, rotation.TransitionEnd}
	if !slices.Equal(saved, want) {
		t.Errorf("saved %v, want %v", saved, want)
	}
	if s := store.Secrets(); s.Rotation != nil || len(s.CA.Accepted) != 0 {
		t.Errorf("the store still records the rotation: %v", s.Rotation)
	}
	for name, n := range c.Nodes {
		if clusterCAs(n) != 1 {
			t.Errorf("%s trusts %d cluster CAs, want the new one alone", name, clusterCAs(n))
		}
	}
}

// Once the refresh is applied, the finish waits for every guard that holds, without saving or
// sending anything. The next Step is due at the earliest Until or RETRY. finishNow passes the
// overridable guards and reports them. Other guards still hold.
func TestStepWaitsAtTheGuards(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	f := newFakeFlavor(c)
	rotation.WithFake(d, f)
	ctx, nodes := t.Context(), c.RotationNodes("a", "b")
	f.guards = []rotation.Guard{
		{Kind: rotation.GuardTime, Name: "finishAfter", Until: time.Now().Add(time.Hour), Overridable: true, Reason: "an hour"},
		{Kind: rotation.GuardHook, Name: "drained", Overridable: true, Reason: "2 objects",
			Hook: &rotation.HookAnswer{Hook: "drained", Node: "a", Answer: "RETRY", Message: "2 objects", After: 30 * time.Second}},
	}
	p := stepUntil(t, d, store, nodes, beginKey, func(p rotation.Progress) bool { return len(p.WaitingFor.Guards) > 0 })
	if len(p.WaitingFor.Guards) != 2 || p.WaitingFor.Guards[0].Target != beginKey.Target || p.RequeueAfter != 30*time.Second {
		t.Fatalf("guards %+v, requeue %s", p.WaitingFor.Guards, p.RequeueAfter)
	}
	c.TakeEvents()
	if p, err := d.Step(ctx, store, nodes, beginKey); err != nil || p.Saved != rotation.TransitionNone || len(p.WaitingFor.Guards) != 2 {
		t.Fatalf("a second step at the guards: %+v, %v", p, err)
	}
	if events := c.TakeEvents(); slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "deliver") }) {
		t.Errorf("a step at the guards delivered %v", events)
	}

	// Only the guard that finishNow cannot pass still holds.
	keep := rotation.Guard{Kind: rotation.GuardHook, Name: "encrypted", Reason: "3 objects",
		Hook: &rotation.HookAnswer{Hook: "encrypted", Node: "a", Answer: "RETRY", Message: "3 objects"}}
	f.guards = append(f.guards, keep)
	now := beginKey
	now.Begin, now.FinishNow = false, true
	p, err := d.Step(ctx, store, nodes, now)
	if err != nil || len(p.WaitingFor.Guards) != 1 || p.WaitingFor.Guards[0].Name != "encrypted" || p.RequeueAfter != rotation.GuardRequeue || len(p.Passed) != 0 {
		t.Fatalf("finishNow at a guard it cannot pass: %+v, %v", p, err)
	}
	f.guards = f.guards[:2]
	if p, err = d.Step(ctx, store, nodes, now); err != nil || p.Saved != rotation.TransitionFinish || len(p.Passed) != 2 || p.Passed[0].Target != beginKey.Target {
		t.Fatalf("finishNow: %+v, %v; want the finish saved and two guards passed", p, err)
	}
}

// A save that conflicts with another writer stores nothing and fails with ErrConflict. The next
// Step loads again and saves.
func TestStepConflict(t *testing.T) {
	c, store, d := newLab(t, "a")
	store.Conflict = true
	if _, err := d.Step(t.Context(), store, c.RotationNodes("a"), beginCA); !errors.Is(err, rotation.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if store.Secrets().Rotation != nil || len(store.Transitions()) != 0 {
		t.Fatal("the conflicting step saved")
	}
	if p, err := d.Step(t.Context(), store, c.RotationNodes("a"), beginCA); err != nil || p.Saved != rotation.TransitionBegin {
		t.Errorf("the step after the conflict: %+v, %v", p, err)
	}
}

// If a save is lost after the nodes took the phase, the next Step saves again without sending the
// phase again. This also works with a new driver, as after a restart.
func TestStepResumesAfterALostSave(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	ctx, nodes := t.Context(), c.RotationNodes("a", "b")
	if _, err := d.Step(ctx, store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	store.Fail = errors.New("the API server did not answer")
	p, err := d.Step(ctx, store, nodes, beginCA)
	if err == nil {
		t.Fatal("the lost save was not an error")
	}
	if store.Secrets().Rotation.Applied || p.Rotation == nil || p.Rotation.Applied {
		t.Fatalf("the lost save recorded the phase applied: %+v", p.Rotation)
	}
	if clusterCAs(c.Nodes["a"]) != 2 || clusterCAs(c.Nodes["b"]) != 2 {
		t.Fatal("the nodes did not take the accept phase")
	}
	c.TakeEvents()
	restarted := &rotation.Driver{Client: "rotation-test"}
	p, err = restarted.Step(ctx, store, nodes, beginCA)
	if err != nil || p.Saved != rotation.TransitionApplied {
		t.Fatalf("the step after the lost save: %+v, %v; want the accept recorded applied", p, err)
	}
	if events := c.TakeEvents(); len(events) != 0 {
		t.Errorf("the nodes were sent the phase again: %v", events)
	}
}

// A failed delivery to one node does not affect the others. A node added during a phase is sent the
// phase before it is recorded as applied. A node that has not confirmed the phase stops it from
// being applied.
func TestStepConvergesANodeAddedMidPhase(t *testing.T) {
	c, store, d := newLab(t, "a", "b", "c")
	ctx := t.Context()
	setDown(c.Nodes["a"], true)
	if _, err := d.Step(ctx, store, c.RotationNodes("a", "b"), beginCA); err != nil {
		t.Fatal(err)
	}
	p, err := d.Step(ctx, store, c.RotationNodes("a", "b"), beginCA)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.WaitingFor.Nodes; len(w) != 1 || w[0].Node != "a" || !w[0].Failed || w[0].Err == nil || p.Rotation.Applied || p.RequeueAfter != rotation.NodeRequeue {
		t.Fatalf("waiting for %+v, applied %v; want a alone, its delivery failed", w, p.Rotation.Applied)
	}
	if clusterCAs(c.Nodes["b"]) != 2 {
		t.Fatal("the failed delivery to a kept b from taking the phase")
	}
	setDown(c.Nodes["a"], false)
	p, err = d.Step(ctx, store, c.RotationNodes("a", "b", "c"), beginCA)
	if err != nil || p.Saved != rotation.TransitionApplied {
		t.Fatalf("%+v, %v; want the accept applied", p, err)
	}
	for _, name := range []string{"a", "c"} {
		if clusterCAs(c.Nodes[name]) != 2 {
			t.Errorf("%s does not trust both cluster CAs", name)
		}
	}
}

// If a node's chalkd does not answer, the Step waits for that node and asks to run again after
// NodeRequeue.
func TestStepWaitsForAnUnreachableNode(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nodes := c.RotationNodes("a", "b")
	nodes[1].Address = ln.Addr().String()
	ln.Close()
	ctx := t.Context()
	if _, err := d.Step(ctx, store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	p, err := d.Step(ctx, store, nodes, beginCA)
	if err != nil {
		t.Fatal(err)
	}
	w := p.WaitingFor.Nodes
	if len(w) != 1 || w[0].Node != "b" || w[0].Err == nil || w[0].What != "b to trust the cluster CAs and node issuers" {
		t.Fatalf("waiting for %+v, want b", w)
	}
	if p.RequeueAfter != rotation.NodeRequeue || p.Rotation.Applied || !slices.Equal(store.Transitions(), []rotation.Transition{rotation.TransitionBegin}) {
		t.Errorf("requeue %v, applied %v, saved %v", p.RequeueAfter, p.Rotation.Applied, store.Transitions())
	}
}

// A Step refuses an unknown target, and a target other than the one that the secrets already
// rotate. It also refuses to run without a recorded rotation unless Begin is set.
func TestStepRefuses(t *testing.T) {
	c, store, d := newLab(t, "a")
	ctx, nodes := t.Context(), c.RotationNodes("a")
	if _, err := d.Step(ctx, store, nodes, rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetCA}}); !errors.Is(err, rotation.ErrNoRotation) {
		t.Errorf("err = %v, want ErrNoRotation", err)
	}
	_, err := d.Step(ctx, store, nodes, rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: "nope"}, Declarations: secretstest.Declarations(), Begin: true})
	if _, ok := errors.AsType[*clustersecrets.ErrRotationRuns](err); ok || err == nil || !strings.Contains(err.Error(), "cluster lab declares no material or group nope") || store.Secrets().Rotating() {
		t.Errorf("err = %v, want a target nothing rotates refused and no rotation begun", err)
	}
	if _, err := d.Step(ctx, store, nodes, rotation.Request{Target: clustersecrets.Target{Cluster: "edge", Name: clustersecrets.TargetCA}, Begin: true}); err == nil || err.Error() != "the secrets file is cluster lab's, not edge's" {
		t.Errorf("err = %v, want a rotation of another cluster refused", err)
	}
	if _, err := d.Step(ctx, store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{clustersecrets.TargetNodeIssuer, "encryptionKey"} {
		_, err = d.Step(ctx, store, nodes, rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: name}, Declarations: secretstest.Declarations(), Begin: true})
		if _, ok := errors.AsType[*clustersecrets.ErrRotationRuns](err); !ok || store.Secrets().Rotation.Target != clustersecrets.TargetCA {
			t.Errorf("%s: err = %v, want ErrRotationRuns", name, err)
		}
	}
}

// revoke gives name a cutoff in the store, or retires it if cutoff is zero, as node revoke does
// between Steps.
func revoke(t *testing.T, store rotation.Store, name string, cutoff time.Time) {
	t.Helper()
	s, version, err := store.Load(t.Context())
	if err == nil && cutoff.IsZero() {
		_, err = s.Retire(name)
	} else if err == nil {
		_, err = s.Revoke(name, "", cutoff)
	}
	if err == nil {
		err = store.Save(t.Context(), s, version, rotation.TransitionNone)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Two kinds of nodes are skipped, and reported once: a node whose certificate was issued before its
// name's cutoff, and a node whose name is retired. A node whose certificate was issued after its
// cutoff takes part.
func TestStepSkipsRevokedNodes(t *testing.T) {
	c, store, d := newLab(t, "a", "b", "c", "d")
	revokedAt := time.Now().Add(time.Hour)
	revoke(t, store, "b", revokedAt)
	cutoff := revokedAt.Truncate(time.Second).Add(time.Second)
	revoke(t, store, "c", time.Time{})
	revoke(t, store, "d", time.Now().Add(-time.Hour))
	var said []string
	sayInto(d, &said)
	nodes := c.RotationNodes("a", "b", "c", "d")
	for range 3 {
		if _, err := d.Step(t.Context(), store, nodes, beginCA); err != nil {
			t.Fatal(err)
		}
	}
	if clusterCAs(c.Nodes["b"]) != 1 || clusterCAs(c.Nodes["c"]) != 1 || clusterCAs(c.Nodes["d"]) != 2 {
		t.Errorf("b trusts %d cluster CAs, c %d, d %d; want b and c skipped and d sent the accept phase", clusterCAs(c.Nodes["b"]), clusterCAs(c.Nodes["c"]), clusterCAs(c.Nodes["d"]))
	}
	b := fmt.Sprintf("skipping b: revoked: its certificate was issued %s, before the cutoff %s",
		pki.IssuedAt(c.Nodes["b"].Cert.Current().Leaf).UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
	for _, line := range []string{b, "skipping c: retired"} {
		if n := slices.Index(said, line); n < 0 || slices.Contains(said[n+1:], line) {
			t.Errorf("said %q, want %q once", said, line)
		}
	}
}

// If a node's name has a cutoff and its certificate cannot be read, because nothing answers at its
// address, the Step waits for it and sends it nothing. The node is skipped once its certificate can
// be read and is older than the cutoff.
func TestStepHoldsARevokedNodeItCannotRead(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	revoke(t, store, "b", time.Now().Add(time.Hour))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nodes := c.RotationNodes("a", "b")
	nodes[1].Address = ln.Addr().String()
	ln.Close()
	if _, err := d.Step(t.Context(), store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	p, err := d.Step(t.Context(), store, nodes, beginCA)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.WaitingFor.Nodes; len(w) != 1 || w[0].Node != "b" || w[0].What != "b's certificate to be read, to check it against its cutoff" || p.Rotation.Applied {
		t.Fatalf("waiting for %+v, applied %v; want b held", w, p.Rotation.Applied)
	}
	nodes = c.RotationNodes("a", "b")
	if p, err := d.Step(t.Context(), store, nodes, beginCA); err != nil || p.Saved != rotation.TransitionApplied || clusterCAs(c.Nodes["b"]) != 1 {
		t.Errorf("%+v, %v; want the accept applied without b", p, err)
	}
}

// A new Driver with the default dialling resumes a rotation of the cluster CA after its switch. A
// revoked node only trusts the old cluster CA, so it refuses the run's admin certificate. The
// Driver still reads the node's certificate, and skips the node instead of waiting for it.
func TestStepSkipsARevokedNodeThatRefusesTheRun(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	revoke(t, store, "b", time.Now().Add(time.Hour))
	nodes := c.RotationNodes("a", "b")
	stepUntil(t, d, store, nodes, beginCA, func(p rotation.Progress) bool {
		return p.Rotation.Phase == clustersecrets.PhaseRefresh
	})
	var said []string
	restarted := &rotation.Driver{Client: "rotation-test"}
	sayInto(restarted, &said)
	p, err := restarted.Step(t.Context(), store, nodes, beginCA)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(p.WaitingFor.Nodes, func(w rotation.NodeWait) bool { return w.Node == "b" }) {
		t.Errorf("waiting for %+v, want b skipped", p.WaitingFor.Nodes)
	}
	if !slices.ContainsFunc(said, func(line string) bool {
		return strings.HasPrefix(line, "skipping b: revoked: its certificate was issued ")
	}) {
		t.Errorf("said %q, want b skipped as revoked", said)
	}
}

// If the save of an applied phase conflicts with another writer, nothing is stored. The next Step
// records the phase as applied without sending the nodes anything.
func TestStepConflictAfterTheNodes(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	ctx, nodes := t.Context(), c.RotationNodes("a", "b")
	if _, err := d.Step(ctx, store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	store.Conflict = true
	if _, err := d.Step(ctx, store, nodes, beginCA); !errors.Is(err, rotation.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if store.Secrets().Rotation.Applied {
		t.Fatal("the conflicting step recorded the phase applied")
	}
	c.TakeEvents()
	if p, err := d.Step(ctx, store, nodes, beginCA); err != nil || p.Saved != rotation.TransitionApplied {
		t.Fatalf("%+v, %v; want the accept applied", p, err)
	}
	if events := c.TakeEvents(); len(events) != 0 {
		t.Errorf("the nodes were sent %v", events)
	}
}

// A node added after its phase was applied is sent the phase. The phase is recorded as applied
// again before the rotation moves on.
func TestStepConvergesANodeAddedToAnAppliedPhase(t *testing.T) {
	c, store, d := newLab(t, "a", "b", "c")
	stepUntil(t, d, store, c.RotationNodes("a", "b"), beginCA, func(p rotation.Progress) bool { return p.Saved == rotation.TransitionApplied })
	c.TakeEvents()
	req := beginCA
	nodes := c.RotationNodes("a", "b", "c")
	if p, err := d.Step(t.Context(), store, nodes, req); err != nil || p.Saved != rotation.TransitionApplied {
		t.Fatalf("%+v, %v; want the accept recorded applied again", p, err)
	}
	if events := c.TakeEvents(); !slices.Equal(events, []string{"c trust"}) || clusterCAs(c.Nodes["c"]) != 2 {
		t.Errorf("events %v, c trusts %d cluster CAs; want c sent both", events, clusterCAs(c.Nodes["c"]))
	}
	if p, err := d.Step(t.Context(), store, nodes, req); err != nil || p.Saved != rotation.TransitionSwitch {
		t.Fatalf("%+v, %v; want the switch saved", p, err)
	}
	if events := c.TakeEvents(); len(events) != 0 {
		t.Errorf("the switch's Step sent %v; want nothing", events)
	}
}

// With IgnoreRevoked, a node takes part even if an earlier Step skipped it as revoked.
func TestStepIgnoreRevokedTakesInSkippedNodes(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	revoke(t, store, "b", time.Time{})
	nodes := c.RotationNodes("a", "b")
	stepUntil(t, d, store, nodes, beginCA, func(p rotation.Progress) bool { return p.Saved == rotation.TransitionApplied })
	if clusterCAs(c.Nodes["b"]) != 1 {
		t.Fatal("the revoked node took the accept phase")
	}
	req := beginCA
	req.IgnoreRevoked = true
	if _, err := d.Step(t.Context(), store, nodes, req); err != nil {
		t.Fatal(err)
	}
	if clusterCAs(c.Nodes["b"]) != 2 {
		t.Error("with IgnoreRevoked, the node skipped before did not take the accept phase")
	}
}

// beginOutOfBand acts like another client on the store: it ends or drops the recorded rotation and
// begins one of kind. With applied, the accept phase of the new rotation is already applied.
func beginOutOfBand(t *testing.T, store rotation.Store, kind clustersecrets.Target, applied bool) {
	t.Helper()
	s, version, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Drop a node issuer's rotation in its accept phase instead of ending it. The nodes still serve
	// certificates of the old node issuer, and ending the rotation would stop accepting them.
	if r := s.Rotation; r != nil && r.Target == clustersecrets.TargetNodeIssuer && r.Phase == clustersecrets.PhaseAccept {
		s.NodeIssuer.Next = nil
		s.Rotation = nil
	}
	for err == nil && s.Rotation != nil && (s.Rotation.Phase != clustersecrets.PhaseFinish || !s.Rotation.Applied) {
		r := s.Rotation
		switch {
		case !r.Applied:
			err = s.RecordApplied(now)
		case r.Phase == clustersecrets.PhaseAccept:
			err = s.SwitchRotation()
		case r.Phase == clustersecrets.PhaseSwitch:
			err = s.RefreshRotation()
		default:
			err = s.FinishRotation()
		}
	}
	if err == nil && s.Rotation != nil {
		err = s.EndRotation()
	}
	if err == nil {
		err = s.BeginRotation(kind, nil, now)
	}
	if err == nil && applied {
		err = s.RecordApplied(now)
	}
	if err == nil {
		err = store.Save(t.Context(), s, version, rotation.TransitionBegin)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A Driver remembers only one rotation. When the store records another one, a node that was skipped
// as revoked takes part again if its cutoff is gone. The new rotation may be of another kind, or a
// new one in the same state.
func TestStepForgetsAnotherRotation(t *testing.T) {
	beginNodeIssuer := rotation.Request{Target: clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, Begin: true, FinishNow: true}
	for _, tc := range []struct {
		name    string
		kind    clustersecrets.Target
		applied bool
		// event is what b is sent in the new rotation.
		event string
	}{
		{"another kind", clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetCA}, false, "b trust"},
		{"the same kind begun anew", clustersecrets.Target{Cluster: "lab", Name: clustersecrets.TargetNodeIssuer}, true, "b node certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, store, d := newLab(t, "a", "b")
			revoke(t, store, "b", time.Now().Add(time.Hour))
			nodes := c.RotationNodes("a", "b")
			stepUntil(t, d, store, nodes, beginNodeIssuer, func(p rotation.Progress) bool { return p.Saved == rotation.TransitionApplied })
			beginOutOfBand(t, store, tc.kind, tc.applied)
			unrevoke(t, store, "b")
			c.TakeEvents()
			req := beginNodeIssuer
			req.Target = tc.kind
			stepUntil(t, d, store, nodes, req, func(p rotation.Progress) bool { return p.Finished != nil })
			if events := c.TakeEvents(); !slices.Contains(events, tc.event) {
				t.Errorf("events %v, want %q: the node skipped as revoked in the rotation before takes part", events, tc.event)
			}
		})
	}
}

// movingStore is a Store that another writer saves to right after the Step's Load, like a second
// Driver on the same Store.
type movingStore struct {
	*rotationtest.Store
	t     *testing.T
	moved bool
}

func (m *movingStore) Load(ctx context.Context) (clustersecrets.Secrets, string, error) {
	s, version, err := m.Store.Load(ctx)
	if err == nil && !m.moved {
		m.moved = true
		if err := m.Store.Save(ctx, s, version, rotation.TransitionNone); err != nil {
			m.t.Fatal(err)
		}
	}
	return s, version, err
}

// If the Store changes between a Step's Load and its deliveries, the Step delivers nothing and
// fails with ErrConflict. The next Step delivers.
func TestStepDeliversNothingOnceTheStoreMovedOn(t *testing.T) {
	c, store, d := newLab(t, "a", "b")
	nodes := c.RotationNodes("a", "b")
	if _, err := d.Step(t.Context(), store, nodes, beginCA); err != nil {
		t.Fatal(err)
	}
	c.TakeEvents()
	moving := &movingStore{Store: store, t: t}
	if _, err := d.Step(t.Context(), moving, nodes, beginCA); !errors.Is(err, rotation.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if events := c.TakeEvents(); len(events) != 0 {
		t.Errorf("the stale Step sent the nodes %v", events)
	}
	if clusterCAs(c.Nodes["a"]) != 1 || clusterCAs(c.Nodes["b"]) != 1 {
		t.Error("a node took the accept phase from the stale Step")
	}
	if _, err := d.Step(t.Context(), moving, nodes, beginCA); err != nil || clusterCAs(c.Nodes["a"]) != 2 {
		t.Errorf("the next Step: %v; a trusts %d cluster CAs, want 2", err, clusterCAs(c.Nodes["a"]))
	}
}

// unrevoke removes name's cutoff from the store.
func unrevoke(t *testing.T, store rotation.Store, name string) {
	t.Helper()
	s, version, err := store.Load(t.Context())
	if err == nil {
		err = s.Unrevoke(name)
	}
	if err == nil {
		err = store.Save(t.Context(), s, version, rotation.TransitionNone)
	}
	if err != nil {
		t.Fatal(err)
	}
}
