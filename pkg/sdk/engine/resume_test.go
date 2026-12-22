package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// deliverUntil runs a delivery of config v2 to the given nodes with the store, as far as until,
// with a trial of a minute. It returns the record that the run left.
func (l *lab) deliverUntil(t *testing.T, store Store, until Until, names ...string) *Record {
	t.Helper()
	var out lines
	e := l.engineOf(&out)
	e.Store = store
	rec, err := e.Plan(context.Background(), Request{Kind: KindDeliver, Nodes: names, Named: names, All: l.names(), Until: until, Try: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ctx, _, err := e.Start(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Run(ctx); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	got, _, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// resume plans req as a resume of rec on a new engine of the lab with the store, resumes it and
// runs it.
func (l *lab) resume(store Store, out *lines, rec *Record, req Request) (Taken, error) {
	e := l.engineOf(out)
	e.Store = store
	req.Resume = rec
	planned, err := e.Plan(context.Background(), req)
	if err != nil {
		return Taken{}, err
	}
	ctx, taken, err := e.Resume(context.Background(), planned)
	if err != nil {
		return taken, err
	}
	return taken, e.Run(ctx)
}

// TestResumeConfirmsAnOpenTrial proves that a resume confirms a trial that the run left open, once
// the delivered gates pass. It does not deliver again, keeps the run's ID and records the resume
// under a new fence.
func TestResumeConfirmsAnOpenTrial(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	if rec.State != Stopped || rec.Plan[0].Nodes["n1"].State != Trial || l.nodes["n1"].trial == nil {
		t.Fatalf("after until deliver: %+v, n1 %+v", rec, rec.Plan[0].Nodes["n1"])
	}
	var out lines
	taken, err := l.resume(store, &out, rec, Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute})
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n := l.nodes["n1"]; n.trial != nil || n.called("ConfirmConfig") != 1 || n.called("ApplyConfig") != 1 {
		t.Errorf("n1 got %v, trial %v\n%s", n.calls, n.trial, &out)
	}
	got, _, _ := store.Load(context.Background())
	if got.ID != rec.ID || got.Started != rec.Started || len(got.Resumes) != 1 || got.Resumes[0].Fence.Generation != taken.Fence.Generation || got.Fence.Generation != taken.Fence.Generation || got.State != Succeeded {
		t.Errorf("record after the resume %+v", got)
	}
	if got.Trail.Entries <= rec.Trail.Entries {
		t.Errorf("trail %+v, before the resume %+v", got.Trail, rec.Trail)
	}
}

// TestResumeRedeliversATrialTheNodeRolledBack proves that a trial that the node rolled back by
// itself is recorded, and that the node gets its delivery again.
func TestResumeRedeliversATrialTheNodeRolledBack(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	n := l.nodes["n1"]
	n.mu.Lock()
	n.config, n.trial = "v1", nil
	n.mu.Unlock()
	var out lines
	if _, err := l.resume(store, &out, rec, Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute}); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n.called("ApplyConfig") != 2 || n.called("ConfirmConfig") != 1 || !out.has("n1: config v2 was rolled back by the node before the run confirmed it") {
		t.Errorf("n1 got %v:\n%s", n.calls, &out)
	}
}

// TestResumeContinuesADeliveryOfSeveralNodes covers a delivery that left the first node's trial
// open. The resume confirms it and continues with the next node, even though a plan of several
// nodes refuses any trial other than the run's.
func TestResumeContinuesADeliveryOfSeveralNodes(t *testing.T) {
	l := newLab(t, "n1", "n2")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1", "n2")
	var out lines
	if _, err := l.resume(store, &out, rec, Request{Kind: KindDeliver, Nodes: []string{"n1", "n2"}, Named: []string{"n1", "n2"}, All: l.names(), Until: UntilConfirm, Try: time.Minute}); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	for _, name := range []string{"n1", "n2"} {
		if n := l.nodes[name]; n.trial != nil || n.config != "v2" || n.called("ApplyConfig") != 1 || n.called("ConfirmConfig") != 1 {
			t.Errorf("%s got %v, trial %v", name, n.calls, n.trial)
		}
	}
}

// TestResumeKeepsPinnedChoices proves that a resume keeps the run's pinned choices, and that its
// hooks try them first.
func TestResumeKeepsPinnedChoices(t *testing.T) {
	l := newLab(t, "cp1", "cp2", "w1")
	store := &MemoryStore{}
	rec, err := l.upgrade(l.engineOf(&lines{}), store, "w1")
	if err != nil {
		t.Fatal(err)
	}
	// The run held w1 once. The resume releases that hold and does not hold the node again.
	if got := rec.Plan[0].Nodes["w1"].Holds; got != 1 {
		t.Fatalf("w1 recorded %d holds, want 1", got)
	}
	rec.Choices = []Choice{{Step: "upgrade/w1/afterReboot/uncordon", Node: "cp2"}}
	rec.State = Stopped
	l.mu.Lock()
	l.events = nil
	l.mu.Unlock()
	var out lines
	if _, err := l.resume(store, &out, rec, l.upgradeRequest(UntilReboot, "w1")); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got := l.taken(); !slices.Contains(got, "uncordon w1 via cp2") {
		t.Errorf("hooks %q, want the uncordon through the pinned cp2", got)
	}
}

// TestResumeRefusesChangedInputs proves that a resume refuses inputs that differ from the recorded
// ones, before it sends anything.
func TestResumeRefusesChangedInputs(t *testing.T) {
	l := newLab(t, "cp1", "w1", "w2")
	store := &MemoryStore{}
	e := l.engineOf(&lines{})
	e.Store = store
	rec, err := e.Plan(context.Background(), l.upgradeRequest(UntilStage, "w1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Start(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	fences := l.nodes["w1"].called("Fence")
	req := l.upgradeRequest(UntilStage, "w1")
	req.Images = map[string]Image{"w1": testImage{"next", root(3)}}
	_, err = l.resume(store, &lines{}, rec, req)
	want := "w1 gets next " + strings.Repeat("03", 6) + " now, and run " + rec.ID + " recorded next " + strings.Repeat("02", 6) + "; rerun without --resume to plan afresh"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
	if l.nodes["w1"].called("Fence") != fences {
		t.Errorf("w1 got %v", l.nodes["w1"].calls)
	}
	// Images are compared by their whole root hash, not by the 12 digits shown in messages.
	req.Images = map[string]Image{"w1": testImage{"next", append(slices.Repeat([]byte{2}, 6), slices.Repeat([]byte{3}, 26)...)}}
	_, err = l.resume(store, &lines{}, rec, req)
	if want := "w1 gets next " + strings.Repeat("02", 6) + " now, and run " + rec.ID + " recorded next " + strings.Repeat("02", 6) + "; rerun without --resume to plan afresh"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
	// An upgrade of every node now includes a node that was added to the cluster files.
	_, err = l.resume(store, &lines{}, rec, l.upgradeRequest(UntilStage, "w1", "w2"))
	if want := "the run now changes w2, which run " + rec.ID + " did not plan; rerun without --resume to plan afresh"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

// TestResumeRefusesOtherFlags proves that a resume refuses descriptor flags that differ from the
// recorded ones, for example from an SDK caller that sets none.
func TestResumeRefusesOtherFlags(t *testing.T) {
	old := &Record{ID: "lab-1", Inputs: Inputs{Set: Options{"acmedb": {"skipVacuum": "true"}}}}
	want := "the flags set are none now, and run lab-1 recorded acmedb.skipVacuum=true; rerun without --resume to plan afresh"
	if err := sameInputs(old, &Record{}); err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
	if err := sameInputs(old, &Record{Inputs: Inputs{Set: Options{"acmedb": {"skipVacuum": "true"}}}}); err != nil {
		t.Errorf("the same flags: %v", err)
	}
	// Flags are compared by value and not by their text in messages, which is the same for these
	// two.
	old.Inputs.Set = Options{"acmedb": {"a": "x, acmedb.b=y"}}
	if err := sameInputs(old, &Record{Inputs: Inputs{Set: Options{"acmedb": {"a": "x", "b": "y"}}}}); err == nil {
		t.Error("other flags that read the same were taken as the same")
	}
}

// TestResumeOfARebootDoesNotRebootAgain covers a reboot that failed after the node rebooted, in the
// wait for its boot or in its release. The resume waits for the boot and releases the node, without
// a second hold or reboot.
func TestResumeOfARebootDoesNotRebootAgain(t *testing.T) {
	for _, failing := range []string{"ensure-booted", "release"} {
		l := newLab(t, "cp1", "w1")
		store := &MemoryStore{}
		req := Request{Kind: KindReboot, Nodes: []string{"w1"}, Named: []string{"w1"}, All: l.names(), Until: UntilReboot, Timeout: 300 * time.Millisecond}
		if failing == "ensure-booted" {
			l.ready = func(context.Context, Exec, string) error { return errors.New("it does not serve yet") }
		} else {
			l.onUncordon = func() error { return errors.New("the API server does not answer") }
		}
		var out lines
		if _, err := l.run(context.Background(), l.engineOf(&out), store, req); err == nil {
			t.Fatalf("%s: the reboot passed\n%s", failing, &out)
		}
		rec, _, _ := store.Load(context.Background())
		if nr := rec.Plan[0].Nodes["w1"]; nr.Step != failing || !nr.Held || nr.Expect == nil || nr.Expect.NotBootID != "0" {
			t.Fatalf("%s: w1 after the failure %+v", failing, nr)
		}
		l.ready, l.onUncordon = nil, nil
		l.mu.Lock()
		l.events = nil
		l.mu.Unlock()
		req.Timeout = 5 * time.Second
		out = lines{}
		if _, err := l.resume(store, &out, rec, req); err != nil {
			t.Fatalf("%s: %v\n%s", failing, err, &out)
		}
		waits := "w1: was sent its reboot before the run was resumed; waiting for it to boot " + statusview.BootImageName(bootImage(root(1)))
		if got := l.taken(); l.nodes["w1"].called("Reboot") != 1 || !slices.Equal(got, []string{"uncordon w1 via cp1"}) || !out.has(waits) {
			t.Errorf("%s: w1 got %v, hooks %q\n%s", failing, l.nodes["w1"].calls, got, &out)
		}
		if got, _, _ := store.Load(context.Background()); got.State != Succeeded || got.Plan[0].Nodes["w1"].Held {
			t.Errorf("%s: record after the resume %+v, w1 %+v", failing, got, got.Plan[0].Nodes["w1"])
		}
	}
}

// TestResumeOfAnUpgradeWaitsForTheRebootItSent covers an upgrade whose node answered its reboot but
// has not gone down yet. The resume waits for the boot, releases the node and does not reboot it
// again.
func TestResumeOfAnUpgradeWaitsForTheRebootItSent(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	store := &MemoryStore{}
	n := l.nodes["w1"]
	n.noBoot = true
	req := l.upgradeRequest(UntilReboot, "w1")
	req.Timeout = 300 * time.Millisecond
	var out lines
	if _, err := l.run(context.Background(), l.engineOf(&out), store, req); err == nil {
		t.Fatalf("the upgrade passed\n%s", &out)
	}
	rec, _, _ := store.Load(context.Background())
	if nr := rec.Plan[0].Nodes["w1"]; nr.Step != "ensure-booted" || !nr.Held {
		t.Fatalf("w1 after the failed wait %+v", nr)
	}
	// The node goes down for its reboot only once the resume waits for it.
	const waiting = "w1: was sent its reboot before the run was resumed; waiting for it to boot next"
	booted := false
	n.mu.Lock()
	n.noBoot, n.onStatus = false, func(bool) error {
		if !booted && out.has(waiting) {
			booted = true
			n.boot++
			n.running, n.staged, n.active = n.staged, n.running, false
		}
		return nil
	}
	n.mu.Unlock()
	l.mu.Lock()
	l.events = nil
	l.mu.Unlock()
	out = lines{}
	if _, err := l.resume(store, &out, rec, l.upgradeRequest(UntilReboot, "w1")); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got := l.taken(); n.called("Reboot") != 1 || n.called("Upgrade") != 1 || !slices.Equal(got, []string{"uncordon w1 via cp1"}) || !slices.Equal(n.running, root(2)) || !out.has(waiting) {
		t.Errorf("w1 got %v, hooks %q, runs %x\n%s", n.calls, got, n.running, &out)
	}
}

// TestResumeAdoptsTheTrialItDelivered covers a delivery that stopped after it sent the config on
// trial but before it recorded the trial. The resume finds the trial on the node, confirms it and
// does not deliver again.
func TestResumeAdoptsTheTrialItDelivered(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	// This is the record if the run's process ended while ApplyConfig was being answered.
	nr := rec.Plan[0].Nodes["n1"]
	nr.State, nr.Step, nr.Trial, nr.Expect = Delivering, "ensure-delivered", nil, &Expect{Version: "v2"}
	rec.State = Running
	var out lines
	if _, err := l.resume(store, &out, rec, Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute}); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n := l.nodes["n1"]; n.trial != nil || n.config != "v2" || n.called("ApplyConfig") != 1 || n.called("ConfirmConfig") != 1 || !out.has("n1: runs config v2 on trial, which the run delivered before it was resumed") {
		t.Errorf("n1 got %v, trial %v\n%s", n.calls, n.trial, &out)
	}
}

// A lost answer to a delivery for good must not strand its reservation.
func TestResumeAfterPermanentDelivery(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	var named []string
	l.constraints = []Constraint{changeConstraint{named: &named}}
	store := &MemoryStore{}
	var out lines
	req := Request{Kind: KindDeliver, Nodes: l.names(), Named: l.names(), All: l.names(), Until: UntilConfirm}
	rec, err := l.run(t.Context(), l.engineOf(&out), store, req)
	if err != nil {
		t.Fatal(err)
	}
	nr := rec.Plan[0].Nodes["w1"]
	nr.State, nr.Step, nr.Expect = Delivering, "ensure-delivered", &Expect{Version: "v2"}
	rec.State, rec.Plan[0].State = Running, Running
	released := 0
	l.deliveredActions = []Hook{{Name: "release", Run: func(context.Context, Exec, string) error {
		released++
		return nil
	}}}
	// Interrupt the first resume after reconciling the node but before
	// running the wave. The next resume still owes the release.
	e := l.engineOf(&out)
	e.Store, req.Resume = store, rec
	planned, err := e.Plan(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Resume(t.Context(), planned); err != nil {
		t.Fatal(err)
	}
	if _, err := l.resume(store, &out, e.Record(), req); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n := l.nodes["w1"]; released != 1 || n.called("ConfirmConfig") != 0 || n.called("ApplyConfig") != 1 {
		t.Errorf("releases %d, calls %v\n%s", released, n.calls, &out)
	}
}

// TestResumeFinishesATrialsRollback covers a delivery that had started to roll a trial back. The
// resume finishes the rollback, or records it if the node has already done so. The trial's failure
// remains, and the run ends as RolledBack.
func TestResumeFinishesATrialsRollback(t *testing.T) {
	for _, rolledBack := range []bool{false, true} {
		l := newLab(t, "n1")
		store := &MemoryStore{}
		rec := l.deliverUntil(t, store, UntilDeliver, "n1")
		// This is the record if the run's process ended while RollbackConfig was being answered.
		nr := rec.Plan[0].Nodes["n1"]
		nr.State, nr.Step, nr.Expect = Trial, "rollback-trial", &Expect{Version: "v1"}
		rec.State = Running
		n := l.nodes["n1"]
		if rolledBack {
			n.mu.Lock()
			n.config, n.trial = "v1", nil
			n.mu.Unlock()
		}
		var out lines
		_, err := l.resume(store, &out, rec, Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute})
		if err == nil || !strings.Contains(err.Error(), "config v2 was not confirmed within its trial") {
			t.Errorf("rolled back %v: err = %v\n%s", rolledBack, err, &out)
		}
		if n.trial != nil || n.config != "v1" || n.called("ConfirmConfig") != 0 || n.called("RollbackConfig") != map[bool]int{false: 1, true: 0}[rolledBack] || n.called("ApplyConfig") != 1 {
			t.Errorf("rolled back %v: n1 got %v, trial %v, config %s\n%s", rolledBack, n.calls, n.trial, n.config, &out)
		}
		if !out.has("n1 runs config v1 again: config v2 was rolled back") {
			t.Errorf("rolled back %v: lines\n%s", rolledBack, &out)
		}
		if got, _, _ := store.Load(context.Background()); got.State != RolledBack || got.Plan[0].Nodes["n1"].State != Pending {
			t.Errorf("rolled back %v: record %+v, n1 %+v", rolledBack, got, got.Plan[0].Nodes["n1"])
		}
	}
}

// upgradeWithConfig runs an upgrade of w1 that delivers config v2 with its image, or withholds
// config. It returns the record as if the run had failed afterwards.
func (l *lab) upgradeWithConfig(t *testing.T, store Store, withhold bool) *Record {
	t.Helper()
	e := l.engineOf(&lines{})
	e.Store = store
	rec, err := e.Plan(context.Background(), l.upgradeRequest(UntilReboot, "w1"))
	if err != nil {
		t.Fatal(err)
	}
	if withhold {
		e.Withhold("config not delivered")
	} else if err := e.SetDelivery("w1", &sdk.Delivery{Encoded: config.Encoded{Version: "v2"}}, ""); err != nil {
		t.Fatal(err)
	}
	ctx, _, err := e.Start(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Run(ctx); err != nil {
		t.Fatal(err)
	}
	got, _, _ := store.Load(context.Background())
	got.State = Failed
	return got
}

// TestResumeKeepsWhetherConfigIsDelivered proves that a resume of an upgrade that withheld config
// also withholds it, even if the credentials now allow it. A resume of an upgrade that delivered
// config refuses to withhold it.
func TestResumeKeepsWhetherConfigIsDelivered(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	store := &MemoryStore{}
	rec := l.upgradeWithConfig(t, store, true)
	var out lines
	e := l.engineOf(&out)
	e.Store = store
	req := l.upgradeRequest(UntilReboot, "w1")
	req.Resume = rec
	planned, err := e.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.SetDelivery("w1", &sdk.Delivery{Encoded: config.Encoded{Version: "v3"}}, "")
	if _, _, err := e.Resume(context.Background(), planned); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if !e.Withheld() || e.Delivery("w1") != nil || !out.has("config not delivered: run "+rec.ID+" withheld it; each node gives the image its pending config, else carries its own over") {
		t.Errorf("withheld %v, delivery %v\n%s", e.Withheld(), e.Delivery("w1"), &out)
	}

	l = newLab(t, "cp1", "w1")
	store = &MemoryStore{}
	rec = l.upgradeWithConfig(t, store, false)
	e = l.engineOf(&lines{})
	e.Store = store
	req = l.upgradeRequest(UntilReboot, "w1")
	req.Resume = rec
	if planned, err = e.Plan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	e.Withhold("config not delivered")
	_, _, err = e.Resume(context.Background(), planned)
	if want := "w1 gets no config now, and run " + rec.ID + " recorded config v2; rerun without --resume to plan afresh"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

// v3FrontEnd gives every node config v3.
type v3FrontEnd struct{ testFrontEnd }

func (v3FrontEnd) Version(context.Context, *client.Conn, string) (string, error) { return "v3", nil }

// TestResumeRefusesAnotherConfigForOneNode proves that a delivery to one node records its version,
// so that a resume refuses another one.
func TestResumeRefusesAnotherConfigForOneNode(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	if got := rec.Inputs.Documents["n1"]; got != "v2" {
		t.Errorf("the record's config of n1 %q, want v2", got)
	}
	rec.State = Failed
	e := l.engineOf(&lines{})
	e.Store, e.FrontEnd = store, v3FrontEnd{}
	planned, err := e.Plan(context.Background(), Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute, Resume: rec})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = e.Resume(context.Background(), planned)
	if want := "n1 gets config v3 now, and run " + rec.ID + " recorded config v2; rerun without --resume to plan afresh"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
	if n := l.nodes["n1"]; n.called("ConfirmConfig") != 0 {
		t.Errorf("n1 got %v", n.calls)
	}
}

// TestAFailedResumeKeepsTheOpenTrial proves that a resume that fails before it settled an open
// trial keeps the trial in the record, so that the next resume settles it.
func TestAFailedResumeKeepsTheOpenTrial(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	rec.State = Failed
	req := Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute}
	e := l.engineOf(&lines{})
	e.Store = store
	req.Resume = rec
	planned, err := e.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	n := l.nodes["n1"]
	n.mu.Lock()
	n.onStatus = func(bool) error { return errors.New("the node does not answer") }
	n.mu.Unlock()
	if _, _, err := e.Resume(context.Background(), planned); err == nil {
		t.Fatal("the resume passed")
	}
	n.mu.Lock()
	n.onStatus = nil
	n.mu.Unlock()
	failed, _, _ := store.Load(context.Background())
	if tr := failed.Plan[0].Nodes["n1"].Trial; tr == nil || tr.Version != "v2" {
		t.Fatalf("n1 after the failed resume %+v", failed.Plan[0].Nodes["n1"])
	}
	var out lines
	if _, err := l.resume(store, &out, failed, req); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n.trial != nil || n.called("ConfirmConfig") != 1 || n.called("ApplyConfig") != 1 {
		t.Errorf("n1 got %v, trial %v\n%s", n.calls, n.trial, &out)
	}
}

// TestResumeRecordsTheTrialItAdopts proves that a resume records a trial that it found on the node
// before it confirms it. A resume after a failed confirmation then still finds the trial.
func TestResumeRecordsTheTrialItAdopts(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	nr := rec.Plan[0].Nodes["n1"]
	nr.State, nr.Step, nr.Trial, nr.Expect = Delivering, "ensure-delivered", nil, &Expect{Version: "v2"}
	rec.State = Running
	req := Request{Kind: KindDeliver, Nodes: []string{"n1"}, Named: []string{"n1"}, All: l.names(), Until: UntilConfirm, Try: time.Minute}
	e := l.engineOf(&lines{})
	e.Store = store
	req.Resume = rec
	planned, err := e.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// The run is stopped after the confirmation was sent but before the node keeps the config.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := l.nodes["n1"]
	n.mu.Lock()
	n.onChange = func(procedure string) {
		if procedure == "ConfirmConfig" {
			n.unconfirmed, n.onChange = 1, nil
			cancel()
		}
	}
	n.mu.Unlock()
	if _, _, err := e.Resume(ctx, planned); err == nil {
		t.Fatal("the resume passed")
	}
	stopped, _, _ := store.Load(context.Background())
	if r := stopped.Plan[0].Nodes["n1"]; r.Step != "ensure-confirmed" || r.Trial == nil || r.Trial.Version != "v2" {
		t.Fatalf("n1 after the stopped confirmation %+v, trial %+v", r, r.Trial)
	}
	var out lines
	if _, err := l.resume(store, &out, stopped, req); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n.trial != nil || n.called("ApplyConfig") != 1 {
		t.Errorf("n1 got %v, trial %v\n%s", n.calls, n.trial, &out)
	}
}

// TestResumeRefusesToLeaveOutAnUnfinishedNode proves that a resume refuses a plan without a node
// that the run did not finish. It accepts a plan without a finished node.
func TestResumeRefusesToLeaveOutAnUnfinishedNode(t *testing.T) {
	l := newLab(t, "cp1", "w1", "w2")
	store := &MemoryStore{}
	if _, err := l.upgrade(l.engineOf(&lines{}), store, "w1", "w2"); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := store.Load(context.Background())
	rec.State = Failed
	w2 := rec.Plan[0].Nodes["w2"]
	w2.State, w2.Step, w2.Held = Rebooting, "ensure-booted", true
	_, err := l.resume(store, &lines{}, rec, l.upgradeRequest(UntilReboot, "w1"))
	if want := "the run now leaves out w2, which run " + rec.ID + " did not finish; rerun without --resume to plan afresh"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
	w2.State, w2.Step, w2.Held = Done, "", false
	var out lines
	if _, err := l.resume(store, &out, rec, l.upgradeRequest(UntilReboot, "w1")); err != nil {
		t.Errorf("leaving out a finished node: %v\n%s", err, &out)
	}
}

// TestResumeOfAFinishedRebootDoesNotRebootAgain covers a reboot whose node is recorded as done but
// whose process ended before it recorded the run's end. The resume does not reboot the node again.
func TestResumeOfAFinishedRebootDoesNotRebootAgain(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	store := &MemoryStore{}
	req := Request{Kind: KindReboot, Nodes: []string{"w1"}, Named: []string{"w1"}, All: l.names(), Until: UntilReboot, Timeout: 5 * time.Second}
	var out lines
	if _, err := l.run(context.Background(), l.engineOf(&out), store, req); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	rec, _, _ := store.Load(context.Background())
	rec.State = Running
	out = lines{}
	if _, err := l.resume(store, &out, rec, req); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if n := l.nodes["w1"]; n.called("Reboot") != 1 || !out.has("w1: rebooted before the run was resumed") {
		t.Errorf("w1 got %v\n%s", n.calls, &out)
	}
	if got, _, _ := store.Load(context.Background()); got.State != Succeeded {
		t.Errorf("record after the resume %+v", got)
	}
}

// TestResumeOfARebootWithoutABootIDDoesNotRebootAgain covers a node that reported no boot ID before
// its reboot but answered it. The resume does not send a second reboot. It cannot tell the new boot
// from the previous one, so it waits until its timeout.
func TestResumeOfARebootWithoutABootIDDoesNotRebootAgain(t *testing.T) {
	l := newLab(t, "cp1", "w1")
	n := l.nodes["w1"]
	n.noBootID = true
	store := &MemoryStore{}
	req := Request{Kind: KindReboot, Nodes: []string{"w1"}, Named: []string{"w1"}, All: l.names(), Until: UntilReboot, Timeout: 300 * time.Millisecond}
	var out lines
	if _, err := l.run(context.Background(), l.engineOf(&out), store, req); err == nil {
		t.Fatalf("the reboot passed\n%s", &out)
	}
	rec, _, _ := store.Load(context.Background())
	if nr := rec.Plan[0].Nodes["w1"]; nr.Step != "ensure-booted" || !nr.Held || nr.Expect == nil || nr.Expect.NotBootID != "" {
		t.Fatalf("w1 after the failure %+v", nr)
	}
	out = lines{}
	_, err := l.resume(store, &out, rec, req)
	if err == nil || !strings.Contains(err.Error(), "cannot be told from the boot before") {
		t.Errorf("err = %v\n%s", err, &out)
	}
	if n.called("Reboot") != 1 || !out.has("w1: was sent its reboot before the run was resumed; waiting for it to boot "+statusview.BootImageName(bootImage(root(1)))) {
		t.Errorf("w1 got %v\n%s", n.calls, &out)
	}
}
