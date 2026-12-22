package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/poll"
)

// TestDisruptPlanChecks proves that a disruption takes exactly one node and needs HandOver. It
// accepts no Until other than reboot, and no NoHold.
func TestDisruptPlanChecks(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	hand := func(context.Context, string) error { return nil }
	for _, c := range []struct {
		name string
		req  Request
		want string
	}{
		{"two nodes", Request{Kind: KindDisrupt, Nodes: []string{"cp1", "w1"}, HandOver: hand}, "a disruption takes one node, not 2"},
		{"no HandOver", Request{Kind: KindDisrupt, Nodes: []string{"w1"}}, "a disruption needs HandOver"},
		{"no hold", Request{Kind: KindDisrupt, Nodes: []string{"w1"}, HandOver: hand, NoHold: true}, "a disruption always holds its node"},
		{"until stage", Request{Kind: KindDisrupt, Nodes: []string{"w1"}, HandOver: hand, Until: UntilStage}, "a run of the kind disrupt stops at reboot, not at stage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out lines
			c.req.All = l.names()
			_, err := l.engineOf(&out).Plan(context.Background(), c.req)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Plan = %v, want %q", err, c.want)
			}
		})
	}
}

// disrupt plans and runs a disruption of w1 with hand as HandOver, and returns the final record.
func (l *lab) disrupt(t *testing.T, out *lines, hand func(context.Context, string) error) (*Record, error) {
	t.Helper()
	store := &MemoryStore{}
	_, err := l.run(context.Background(), l.engineOf(out), store, l.disruptRequest(hand))
	rec, _, lerr := store.Load(context.Background())
	if lerr != nil {
		t.Fatal(lerr)
	}
	return rec, err
}

// disruptRequest returns a disruption of w1 with hand as HandOver.
func (l *lab) disruptRequest(hand func(context.Context, string) error) Request {
	return Request{Kind: KindDisrupt, Nodes: []string{"w1"}, All: l.names(), HandOver: hand, Timeout: 5 * time.Second}
}

// TestDisruptKeepsTheBoot covers a node that keeps its boot, as after a live migration. The run
// holds the node, hands it over, waits until it is healthy and releases it. It does not reboot the
// node itself.
func TestDisruptKeepsTheBoot(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	var out lines
	var handed []string
	rec, err := l.disrupt(t, &out, func(_ context.Context, node string) error {
		handed = append(handed, node)
		return nil
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got := l.nodes["w1"].called("Reboot"); got != 0 {
		t.Errorf("the engine sent %d Reboots", got)
	}
	if !slices.Equal(handed, []string{"w1"}) {
		t.Errorf("handed over %v", handed)
	}
	if got, want := l.taken(), []string{"drain w1 via cp1", "uncordon w1 via cp1"}; !slices.Equal(got, want) {
		t.Errorf("hooks %q, want %q", got, want)
	}
	if nr := rec.Plan[0].Nodes["w1"]; !out.has("w1: handed over") || rec.State != Succeeded || nr.State != Done || nr.Held {
		t.Errorf("state %s, w1 %+v, lines:\n%s", rec.State, nr, &out)
	}
}

// TestDisruptReleasesWithoutHoldActions proves that the node is released as after a reboot even if
// the policy's hold has only gates.
func TestDisruptReleasesWithoutHoldActions(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	l.noDrain = true
	var out lines
	rec, err := l.disrupt(t, &out, func(context.Context, string) error { return nil })
	if got, want := l.taken(), []string{"uncordon w1 via cp1"}; err != nil || rec.State != Succeeded || !slices.Equal(got, want) {
		t.Errorf("err %v, state %s, hooks %q, want %q\n%s", err, rec.State, got, want, &out)
	}
}

// TestDisruptAcrossAReboot proves that a node that rebooted while handed over, for example for a
// firmware update, is found healthy in its new boot.
func TestDisruptAcrossAReboot(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	var out lines
	rec, err := l.disrupt(t, &out, func(context.Context, string) error {
		l.nodes["w1"].interrupt()
		return nil
	})
	if err != nil || rec.State != Succeeded || l.nodes["w1"].boot != 1 || l.nodes["w1"].called("Reboot") != 0 {
		t.Fatalf("err %v, state %s, boots %d\n%s", err, rec.State, l.nodes["w1"].boot, &out)
	}
}

// TestDisruptNotHandedOver proves that the node is released at once, without a health check, if the
// request is withdrawn before approval.
func TestDisruptNotHandedOver(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	var out lines
	rec, err := l.disrupt(t, &out, func(context.Context, string) error { return ErrNotHandedOver })
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if rec.State != Succeeded || rec.Reason != "not handed over" || !out.has("w1: not handed over; released") || strings.Contains(out.String(), "found healthy") {
		t.Errorf("state %s reason %q\n%s", rec.State, rec.Reason, &out)
	}
	if got, want := l.taken(), []string{"drain w1 via cp1", "uncordon w1 via cp1"}; !slices.Equal(got, want) {
		t.Errorf("hooks %q, want %q", got, want)
	}
}

// TestDisruptHandOverFails proves that the node stays held if HandOver fails, because the
// infrastructure may have interrupted it.
func TestDisruptHandOverFails(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	var out lines
	rec, err := l.disrupt(t, &out, func(context.Context, string) error { return errors.New("the Machine is gone") })
	if err == nil || !strings.Contains(err.Error(), "the Machine is gone; it stays drained") {
		t.Fatalf("err %v\n%s", err, &out)
	}
	if nr := rec.Plan[0].Nodes["w1"]; rec.State != Failed || !nr.Held || slices.Contains(l.taken(), "uncordon w1 via cp1") {
		t.Errorf("state %s, w1 %+v, hooks %q", rec.State, nr, l.taken())
	}
}

// TestDisruptResumesAtHandedOver proves that resuming a run recorded at the hand-over calls
// HandOver again but does not hold the node again.
func TestDisruptResumesAtHandedOver(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	store := &MemoryStore{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out lines
	_, err := l.run(ctx, l.engineOf(&out), store, l.disruptRequest(func(ctx context.Context, _ string) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}))
	if err == nil {
		t.Fatal("the stopped run succeeded")
	}
	rec, _, _ := store.Load(context.Background())
	if nr := resumedNode(rec, "w1"); nr == nil || nr.State != HandedOver || !nr.Held {
		t.Fatalf("w1 recorded %+v", nr)
	}
	calls := 0
	if _, err := l.resume(store, &out, rec, l.disruptRequest(func(context.Context, string) error { calls++; return nil })); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got, want := l.taken(), []string{"drain w1 via cp1", "uncordon w1 via cp1"}; calls != 1 || !slices.Equal(got, want) {
		t.Errorf("HandOver called %d times; hooks %q, want %q", calls, got, want)
	}
	if rec, _, _ := store.Load(context.Background()); rec.State != Succeeded {
		t.Errorf("the resume ended %s\n%s", rec.State, &out)
	}
}

// TestDisruptStopsBeforeTheHandOver proves that a stop before the hand-over releases the node with
// its completion actions and does not call HandOver.
func TestDisruptStopsBeforeTheHandOver(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.hold2 = func(ctx context.Context, _ string) error {
		cancel()
		return ctx.Err()
	}
	store := &MemoryStore{}
	var out lines
	called := false
	_, err := l.run(ctx, l.engineOf(&out), store, l.disruptRequest(func(context.Context, string) error { called = true; return nil }))
	if err == nil || called {
		t.Fatalf("err %v, HandOver called %v\n%s", err, called, &out)
	}
	if got, want := l.taken(), []string{"drain w1 via cp1", "hold2 w1", "uncordon w1 via cp1"}; !slices.Equal(got, want) {
		t.Errorf("hooks %q, want %q", got, want)
	}
	if rec, _, _ := store.Load(context.Background()); rec.State != Stopped || rec.Plan[0].Nodes["w1"].Held {
		t.Errorf("record %s, w1 %+v", rec.State, rec.Plan[0].Nodes["w1"])
	}
}

// TestDisruptGateDenies proves that a denial by a beforeReboot gate fails the run before the node
// is held or handed over.
func TestDisruptGateDenies(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	l.gate = func(context.Context, Exec, string) error { return poll.Permanent{Err: errors.New("DENIED quorum")} }
	var out lines
	called := false
	rec, err := l.disrupt(t, &out, func(context.Context, string) error { called = true; return nil })
	if err == nil || called || rec.State != Failed || rec.Plan[0].Nodes["w1"].Held {
		t.Fatalf("err %v, called %v, state %s\n%s", err, called, rec.State, &out)
	}
	if got := l.taken(); len(got) != 0 {
		t.Errorf("hooks %q for a node never held", got)
	}
}

// TestDisruptRefusesRecover proves that a disruption cannot be combined with Recover. Without the
// flavor's policy, nothing would hold the node.
func TestDisruptRefusesRecover(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	req := l.disruptRequest(func(context.Context, string) error { return nil })
	req.Recover = true
	if _, err := l.engineOf(&lines{}).Plan(context.Background(), req); err == nil || !strings.Contains(err.Error(), "a disruption always holds its node") {
		t.Fatalf("Plan = %v", err)
	}
}

// TestDisruptReleasesWhenTheStatusUnderTheHoldFails proves that a failure between the hold and the
// hand-over releases the node, because nothing has interrupted it.
func TestDisruptReleasesWhenTheStatusUnderTheHoldFails(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	failing := false
	l.hold2 = func(context.Context, string) error { failing = true; return nil }
	l.nodes["w1"].onStatus = func(bool) error {
		if failing {
			failing = false
			return errors.New("the answer was lost")
		}
		return nil
	}
	var out lines
	called := false
	rec, err := l.disrupt(t, &out, func(context.Context, string) error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("err %v, HandOver called %v\n%s", err, called, &out)
	}
	if got, want := l.taken(), []string{"drain w1 via cp1", "hold2 w1", "uncordon w1 via cp1"}; !slices.Equal(got, want) {
		t.Errorf("hooks %q, want %q", got, want)
	}
	if nr := rec.Plan[0].Nodes["w1"]; rec.State != Failed || nr.Held {
		t.Errorf("state %s, w1 %+v", rec.State, nr)
	}
}

// stopAt is a store that stops the run once it has saved a record with w1 at the given step.
type stopAt struct {
	MemoryStore
	step   string
	cancel context.CancelFunc
}

func (s *stopAt) Save(ctx context.Context, rec *Record, version string) (string, error) {
	v, err := s.MemoryStore.Save(ctx, rec, version)
	if nr := resumedNode(rec, "w1"); err == nil && nr != nil && nr.Step == s.step {
		s.cancel()
	}
	return v, err
}

// TestDisruptStopBeforeHandOverIsSent stops the run after the hand-over was recorded but before
// HandOver was called. The node is released and the record says that it was not handed over. A
// resume then holds the node again before it hands it over.
func TestDisruptStopBeforeHandOverIsSent(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &stopAt{step: "hand-over", cancel: cancel}
	var out lines
	called := 0
	hand := func(context.Context, string) error { called++; return nil }
	if _, err := l.run(ctx, l.engineOf(&out), store, l.disruptRequest(hand)); err == nil || called != 0 {
		t.Fatalf("err %v, HandOver called %d times\n%s", err, called, &out)
	}
	rec, _, _ := store.Load(context.Background())
	if nr := resumedNode(rec, "w1"); nr.Held || nr.Expect != nil || nr.State == HandedOver {
		t.Fatalf("w1 recorded %+v", nr)
	}
	store.step = ""
	if _, err := l.resume(store, &out, rec, l.disruptRequest(hand)); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	want := []string{"drain w1 via cp1", "uncordon w1 via cp1", "drain w1 via cp1", "uncordon w1 via cp1"}
	if got := l.taken(); called != 1 || !slices.Equal(got, want) {
		t.Errorf("HandOver called %d times; hooks %q, want %q", called, got, want)
	}
}

// TestDisruptStopAfterHandOverKeepsTheHold proves that a stop during the wait after HandOver keeps
// the node held, because it is not yet known to be healthy.
func TestDisruptStopAfterHandOverKeepsTheHold(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.ready = func(context.Context, Exec, string) error {
		cancel()
		return errors.New("it does not serve yet")
	}
	store := &MemoryStore{}
	var out lines
	if _, err := l.run(ctx, l.engineOf(&out), store, l.disruptRequest(func(context.Context, string) error { return nil })); err == nil {
		t.Fatal("the stopped run passed")
	}
	if got, want := l.taken(), []string{"drain w1 via cp1"}; !slices.Equal(got, want) {
		t.Errorf("hooks %q, want %q", got, want)
	}
	if rec, _, _ := store.Load(context.Background()); !resumedNode(rec, "w1").Held {
		t.Errorf("w1 recorded %+v", resumedNode(rec, "w1"))
	}
}

// endFails is a store that fails to save an ended record, like an executor that exits before it
// saves the run's end.
type endFails struct{ MemoryStore }

func (s *endFails) Save(ctx context.Context, rec *Record, version string) (string, error) {
	if rec.ID != "" && rec.State != Running {
		return "", errors.New("the executor exited")
	}
	return s.MemoryStore.Save(ctx, rec, version)
}

// TestDisruptWithdrawalSurvivesAResume proves that a resumed withdrawn disruption still ends with
// its reason if its end was never saved.
func TestDisruptWithdrawalSurvivesAResume(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	store := &endFails{}
	var out lines
	withdrawn := func(context.Context, string) error { return ErrNotHandedOver }
	if _, err := l.run(context.Background(), l.engineOf(&out), store, l.disruptRequest(withdrawn)); err == nil {
		t.Fatal("the run's end was saved")
	}
	rec, _, _ := store.Load(context.Background())
	if nr := resumedNode(rec, "w1"); nr.State != Done {
		t.Fatalf("w1 recorded %+v", nr)
	}
	var again lines
	e := l.engineOf(&again)
	e.Store = &store.MemoryStore
	req := l.disruptRequest(withdrawn)
	req.Resume = rec
	planned, err := e.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, _, err := e.Resume(context.Background(), planned)
	if err == nil {
		err = e.Run(ctx)
	}
	if end := e.Record(); err != nil || end.State != Succeeded || end.Reason != "not handed over" {
		t.Errorf("err %v, record %s (%s)\n%s", err, end.State, end.Reason, &again)
	}
}
