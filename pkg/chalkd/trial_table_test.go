package chalkd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// The conditions and outcomes used in the transition table.
const (
	// The trial's record: as first written, after a failed rollback that did not change the node,
	// and after a failed rollback that did.
	recFresh   = "fresh"
	recFailed  = "failed"
	recChanged = "changed"

	// The trial's slot:
	//   - applied: it runs the config on trial, with the one from before as its previous config.
	//   - unpublished: it was never written, as after a crash between the record and the slot.
	//   - ended: it runs the config from before the trial again.
	//   - lost: it runs neither config.
	//   - unreadable: it cannot be read.
	slotApplied     = "applied"
	slotUnpublished = "unpublished"
	slotEnded       = "ended"
	slotLost        = "lost"
	slotUnreadable  = "unreadable"
)

// trialRow is a row of the transition table. It says what happens after an event, given the record,
// the slot and whether the deadline has passed.
type trialRow struct {
	record, slot string
	// past says that the deadline has passed.
	past  bool
	event trialEvent
	do    trialAction
	// why, code and msg describe the refusal, for trialRefuse.
	why  trialRefusal
	code connect.Code
	msg  string
}

// trialTable lists what chalkd does with an open trial for each event, and for each record, slot
// and time that makes a difference.
var trialTable = []trialRow{
	{record: recFresh, slot: slotApplied, event: trialStarted, do: trialArm},
	{record: recFresh, slot: slotApplied, past: true, event: trialStarted, do: trialRollBack},
	{record: recFailed, slot: slotApplied, past: true, event: trialStarted, do: trialRollBack},
	{record: recFresh, slot: slotUnpublished, event: trialStarted, do: trialFinish},
	{record: recFresh, slot: slotEnded, event: trialStarted, do: trialFinish},
	{record: recFresh, slot: slotEnded, past: true, event: trialStarted, do: trialFinish},
	{record: recFresh, slot: slotLost, event: trialStarted, do: trialDrop},
	{record: recFresh, slot: slotUnreadable, event: trialStarted, do: trialArm},
	{record: recFresh, slot: slotUnreadable, past: true, event: trialStarted, do: trialRetry},

	// When the timer fires, the deadline has passed. The time in the record is not checked again.
	{record: recFresh, slot: slotApplied, event: trialExpired, do: trialRollBack},
	{record: recFresh, slot: slotApplied, past: true, event: trialExpired, do: trialRollBack},
	{record: recFailed, slot: slotApplied, past: true, event: trialExpired, do: trialRollBack},
	{record: recFresh, slot: slotUnpublished, past: true, event: trialExpired, do: trialFinish},
	{record: recFresh, slot: slotEnded, past: true, event: trialExpired, do: trialFinish},
	{record: recChanged, slot: slotEnded, past: true, event: trialExpired, do: trialFinish},
	{record: recFresh, slot: slotLost, past: true, event: trialExpired, do: trialDrop},
	{record: recFresh, slot: slotUnreadable, past: true, event: trialExpired, do: trialRetry},

	{record: recFresh, slot: slotApplied, event: trialConfirming, do: trialConfirm},
	{record: recFresh, slot: slotApplied, past: true, event: trialConfirming, do: trialRefuse, why: refusePastDeadline, code: connect.CodeFailedPrecondition, msg: "ended at its deadline"},
	{record: recFailed, slot: slotApplied, past: true, event: trialConfirming, do: trialConfirm},
	{record: recChanged, slot: slotApplied, past: true, event: trialConfirming, do: trialRefuse, why: refuseRollbackChanged, code: connect.CodeFailedPrecondition, msg: "failed after it changed the node"},
	{record: recFresh, slot: slotUnpublished, event: trialConfirming, do: trialRefuse, why: refuseNotApplied, code: connect.CodeFailedPrecondition, msg: "the node does not run config"},
	{record: recFresh, slot: slotEnded, event: trialConfirming, do: trialRefuse, why: refuseNotApplied, code: connect.CodeFailedPrecondition, msg: "the node does not run config"},
	{record: recFresh, slot: slotLost, event: trialConfirming, do: trialRefuse, why: refuseNotApplied, code: connect.CodeFailedPrecondition, msg: "the node does not run config"},
	{record: recFresh, slot: slotUnreadable, event: trialConfirming, do: trialRefuse, why: refuseSlotUnreadable, code: connect.CodeInternal, msg: "read the trial's config slot"},
	{record: recFresh, slot: slotUnreadable, past: true, event: trialConfirming, do: trialRefuse, why: refusePastDeadline, code: connect.CodeFailedPrecondition, msg: "ended at its deadline"},
	{record: recChanged, slot: slotUnreadable, past: true, event: trialConfirming, do: trialRefuse, why: refuseRollbackChanged, code: connect.CodeFailedPrecondition, msg: "failed after it changed the node"},

	{record: recFresh, slot: slotApplied, event: trialChanging, do: trialRefuse, why: refuseOnTrial, code: connect.CodeFailedPrecondition, msg: "is on trial until"},
	{record: recFresh, slot: slotApplied, past: true, event: trialChanging, do: trialRefuse, why: refuseOnTrial, code: connect.CodeFailedPrecondition, msg: "is on trial until"},
	{record: recFresh, slot: slotUnpublished, event: trialChanging, do: trialFinish},
	{record: recFresh, slot: slotEnded, event: trialChanging, do: trialFinish},
	{record: recChanged, slot: slotEnded, past: true, event: trialChanging, do: trialFinish},
	{record: recFresh, slot: slotLost, event: trialChanging, do: trialDrop},
	{record: recFresh, slot: slotUnreadable, event: trialChanging, do: trialRefuse, why: refuseOnTrial, code: connect.CodeFailedPrecondition, msg: "is on trial until"},
}

func (row trialRow) name() string {
	when := "before"
	if row.past {
		when = "past"
	}
	event := map[trialEvent]string{trialDelivered: "delivered", trialStarted: "restart", trialExpired: "expire", trialConfirming: "confirm", trialChanging: "change"}[row.event]
	return strings.Join([]string{event, row.record, row.slot, when}, "/")
}

// trial returns the record of row's trial at now, as passed to decideTrial. It does not set up a
// slot.
func (row trialRow) trial(now time.Time) trialRecord {
	r := trialRecord{Version: "v2", Previous: "v1", Deadline: now.Add(time.Hour)}
	if row.past {
		r.Deadline = now.Add(-time.Minute)
	}
	switch row.record {
	case recFailed:
		r.Error, r.Attempts = "an output failed", 1
	case recChanged:
		r.Error, r.Attempts, r.Changed = "a restart failed", 1, true
	}
	return r
}

// TestDecideTrial checks decideTrial against each row of trialTable. It also checks that the end of
// a trial's delivery is decided like chalkd's start, that the deadline is armed for the recorded
// time or at once if it has passed, and that decisions caused by an unreadable slot carry its
// error.
func TestDecideTrial(t *testing.T) {
	now := time.Now()
	states := map[string]trialState{slotApplied: trialApplied, slotUnpublished: trialEnded, slotEnded: trialEnded, slotLost: trialLost, slotUnreadable: trialLost}
	unreadable := errors.New("is a directory")
	for _, row := range trialTable {
		var slotErr error
		if row.slot == slotUnreadable {
			slotErr = unreadable
		}
		r := row.trial(now)
		events := []trialEvent{row.event}
		if row.event == trialStarted {
			events = append(events, trialDelivered)
		}
		for _, ev := range events {
			d := decideTrial(ev, r, states[row.slot], slotErr, now)
			want := trialDecision{action: row.do, refusal: row.why, err: slotErr}
			// On a node, a deadline that has passed fires as soon as it is armed, and trialExpired
			// decides what happens.
			if ev != trialExpired && (row.do == trialRollBack || row.do == trialRetry) {
				if e := decideTrial(trialExpired, r, states[row.slot], slotErr, now); e != want {
					t.Errorf("%s: the expiry's decision %+v, want %+v", row.name(), e, want)
				}
				want = trialDecision{action: trialArm, err: slotErr}
			}
			if want.action == trialArm {
				want.after = r.Deadline.Sub(now)
			}
			if d != want {
				row.event = ev
				t.Errorf("%s: decision %+v, want %+v", row.name(), d, want)
			}
		}
	}
}

// tableTrial sets up the trial of row on s and returns its record.
func tableTrial(t *testing.T, s *Server, row trialRow) trialRecord {
	t.Helper()
	var rec trialRecord
	if row.slot == slotUnpublished {
		rec = trialRecord{Slot: filepath.Base(slotOf(t, s)), Version: hashOf(t, nextConfig), Previous: hashOf(t, baseConfig)}
	} else {
		rec = recordTrial(t, s, nextConfig)
	}
	rec.Deadline = time.Now().Add(time.Hour).UTC()
	if row.past {
		rec.Deadline = time.Now().Add(-time.Minute).UTC()
	}
	switch row.record {
	case recFailed:
		rec.Error, rec.Attempts = "an output failed", 1
	case recChanged:
		rec.Error, rec.Attempts, rec.Changed = "a restart failed", 1, true
	}
	dir := slotOf(t, s)
	switch row.slot {
	case slotEnded:
		if err := slot.RestorePrevious(dir); err != nil {
			t.Fatal(err)
		}
	case slotLost:
		rec.Version, rec.Previous = "v8", "v9"
	case slotUnreadable:
		version := filepath.Join(dir, "version")
		if err := os.Remove(version); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(version, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// slotLinks returns the targets of the running image's slot link and its previous link.
func slotLinks(t *testing.T, s *Server) [2]string {
	t.Helper()
	dir := slotOf(t, s)
	running, _ := os.Readlink(dir)
	previous, _ := os.Readlink(slot.Previous(dir))
	return [2]string{running, previous}
}

// runTrialEvent triggers row's event for the trial on s. If that arms a deadline that fires at
// once, it waits for it.
func runTrialEvent(s *Server, row trialRow, rec trialRecord) error {
	switch row.event {
	case trialStarted:
		s.ResumeTrial(context.Background())
		synctest.Wait()
	case trialExpired:
		expire(s, rec)
	case trialConfirming:
		return sendConfirm(s, rec.Version)
	case trialChanging:
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.refuseOnTrial("a change", false)
	}
	return nil
}

// TestTrialTransitions checks every row of trialTable on a test server: what the slot runs, the
// record, the deadline and the commands that ran.
func TestTrialTransitions(t *testing.T) {
	for _, row := range trialTable {
		t.Run(row.name(), func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				s := trialServer(t)
				s.trial.retryAfter = time.Hour
				rec := tableTrial(t, s, row)
				before := slotLinks(t, s)
				runner := s.Run.(*tooltest.Runner)
				runner.ResetCalls()
				err := runTrialEvent(s, row, rec)
				checkTrialRow(t, s, row, rec, err, before, runner)
			})
		})
	}
}

// checkTrialRow checks that the state of s after the event matches row.
func checkTrialRow(t *testing.T, s *Server, row trialRow, rec trialRecord, err error, before [2]string, runner *tooltest.Runner) {
	t.Helper()
	if row.do == trialRefuse {
		if codeOf(err) != row.code || err == nil || !strings.Contains(err.Error(), row.msg) {
			t.Errorf("err = %v, want %v %q", err, row.code, row.msg)
		}
	} else if err != nil {
		t.Errorf("err = %v", err)
	}
	s.mu.Lock()
	got, open, rerr := readTrial(s.Paths.StateDir)
	armed := s.trial.timer != nil
	s.mu.Unlock()
	if rerr != nil {
		t.Fatal(rerr)
	}
	after := slotLinks(t, s)
	running, _ := slot.Version(slotOf(t, s))
	switch row.do {
	case trialArm, trialRefuse:
		if !open || !got.sameTrial(rec) {
			t.Errorf("the record is %+v, open %v; want %+v", got, open, rec)
		}
		if after != before {
			t.Errorf("the slot changed from %v to %v", before, after)
		}
		if row.do == trialArm && !armed {
			t.Error("the deadline is not armed")
		}
	case trialRetry:
		if !open || got.Attempts != rec.Attempts+1 || !strings.Contains(got.Error, "read the config of the trial's slot") || got.Changed {
			t.Errorf("the record is %+v, open %v; want the failed attempt", got, open)
		}
		if !armed {
			t.Error("the retry is not armed")
		}
	case trialFinish, trialDrop, trialRollBack, trialConfirm:
		if open {
			t.Errorf("the record %+v stays", got)
		}
		if armed {
			t.Error("a deadline is armed")
		}
	}
	switch row.do {
	case trialFinish:
		// If the delivery never started, delivering the previous config again restarts nothing.
		if running != rec.Previous || row.slot != slotUnpublished && len(runner.Calls) == 0 {
			t.Errorf("the node runs %s after %v, want %s delivered again", running, runner.Calls, rec.Previous)
		}
	case trialDrop:
		if after != before || len(runner.Calls) != 0 {
			t.Errorf("the slot changed from %v to %v, and %v ran", before, after, runner.Calls)
		}
	case trialRollBack:
		checkRolledBack(t, s, rec)
	case trialConfirm:
		if running != rec.Version {
			t.Errorf("the node runs %s, want %s", running, rec.Version)
		}
	}
}

// TestTrialExpiryAfterConfirmation checks that a deadline that fires after the trial was confirmed
// changes nothing. The confirmation stopped the deadline, and it finds that out.
func TestTrialExpiryAfterConfirmation(t *testing.T) {
	s := trialServer(t)
	rec := openTrialOf(t, s, nextConfig)
	s.mu.Lock()
	armed := s.trial.armed
	s.mu.Unlock()
	if err := sendConfirm(s, rec.Version); err != nil {
		t.Fatal(err)
	}
	runner := s.Run.(*tooltest.Runner)
	runner.ResetCalls()
	s.expireTrial(rec.Version, rec.Deadline, armed)
	if trialOpenOn(t, s) {
		t.Error("a trial is open")
	}
	if v, _ := slot.Version(slotOf(t, s)); v != rec.Version || len(runner.Calls) != 0 {
		t.Errorf("the node runs %s after %v, want %s left alone", v, runner.Calls, rec.Version)
	}
}

// TestTrialConfirmationMeetsItsExpiry lets a confirmation and the trial's deadline wait for the
// lock together. Whichever runs first ends the trial, and the other finds it ended and does not
// change the node's config. If the deadline runs during the confirmation's health check, the trial
// is rolled back and the confirmation is refused.
func TestTrialConfirmationMeetsItsExpiry(t *testing.T) {
	t.Run("at the lock", func(t *testing.T) {
		s := trialServer(t)
		rec := openTrialOf(t, s, nextConfig)
		s.mu.Lock()
		armed := s.trial.armed
		confirmed, expired := make(chan error, 1), make(chan struct{})
		go func() { confirmed <- sendConfirm(s, rec.Version) }()
		go func() {
			s.expireTrial(rec.Version, rec.Deadline, armed)
			close(expired)
		}()
		waitForLock(t, "(*Server).ConfirmConfig")
		waitForLock(t, "(*Server).expireTrial")
		s.mu.Unlock()
		err := <-confirmed
		<-expired
		if trialOpenOn(t, s) {
			t.Error("a trial is open")
		}
		v, _ := slot.Version(slotOf(t, s))
		switch {
		case err == nil && v == rec.Version:
		case codeOf(err) == connect.CodeFailedPrecondition && strings.Contains(err.Error(), "no trial is open, and the node runs config "+rec.Previous):
			checkRolledBack(t, s, rec)
		default:
			t.Errorf("the confirmation: %v, and the node runs %s; want it confirmed or rolled back", err, v)
		}
	})
	t.Run("during the health check", func(t *testing.T) {
		s := trialServer(t)
		rec := openTrialOf(t, s, nextConfig)
		s.Healthy = func(context.Context, []string) error {
			expire(s, rec)
			return nil
		}
		err := sendConfirm(s, rec.Version)
		if codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "no trial is open, and the node runs config "+rec.Previous) {
			t.Errorf("err = %v, want the trial rolled back", err)
		}
		if trialOpenOn(t, s) {
			t.Error("a trial is open")
		}
		checkRolledBack(t, s, rec)
	})
}
