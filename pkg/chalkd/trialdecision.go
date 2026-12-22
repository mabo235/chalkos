package chalkd

import "time"

// trialEvent is what has chalkd decide about an open trial.
type trialEvent int

const (
	// trialDelivered: the trial's delivery ended, whether it went through or failed.
	trialDelivered trialEvent = iota
	// trialStarted: chalkd started with the trial open.
	trialStarted
	// trialExpired: the trial's deadline, or the retry of its rollback, fired.
	trialExpired
	// trialConfirming: a client asks to confirm the trial.
	trialConfirming
	// trialChanging: another change of the node asks whether it may go ahead.
	trialChanging
)

// trialAction is what chalkd does about an open trial.
type trialAction int

const (
	// trialArm arms the deadline to fire after trialDecision.after; the trial stays open.
	trialArm trialAction = iota
	// trialRetry records trialDecision.err as a failed rollback that left the node as it was, and
	// arms the deadline to try again.
	trialRetry
	// trialFinish delivers the config from before the trial again, then removes the record.
	trialFinish
	// trialDrop removes the record of a lost trial and leaves the node as it is.
	trialDrop
	// trialRollBack rolls the config back to the one from before the trial, then removes the
	// record.
	trialRollBack
	// trialConfirm removes the record and writes what the trial's delivery held back.
	trialConfirm
	// trialRefuse refuses the request for trialDecision.refusal and leaves the trial as it is.
	trialRefuse
)

// trialRefusal is why a request is refused during a trial.
type trialRefusal int

const (
	// refuseOnTrial: a change waits until the trial is confirmed or rolled back.
	refuseOnTrial trialRefusal = iota
	// refusePastDeadline: the deadline passed, and no rollback at it failed yet.
	refusePastDeadline
	// refuseRollbackChanged: a rollback failed after it changed the node, which only a retry or a
	// rollback on request finishes.
	refuseRollbackChanged
	// refuseSlotUnreadable: the slot cannot be read, so nothing says what the node runs.
	refuseSlotUnreadable
	// refuseNotApplied: the slot runs other than the config on trial with the one from before it
	// as its previous config.
	refuseNotApplied
)

// trialDecision is what chalkd does about an open trial, and on what evidence.
type trialDecision struct {
	action  trialAction
	refusal trialRefusal
	// after is the time until the deadline, for trialArm; not positive when it passed.
	after time.Duration
	// err is why the trial's slot could not be read when the decision rests on that.
	err error
}

// decideTrial decides what follows ev for the open trial r, whose slot stands at st or could not
// be read for slotErr, at now. It reads and writes nothing: the caller holds the locks, has
// checked that r is the record the event is about, and carries the decision out.
//
// An unreadable slot leaves the decision to the deadline: the deadline is armed, a change is
// refused, and the deadline records the failure and tries again. A slot that runs the config from
// before the trial gets that config delivered again, which finishes the trial, and a lost trial
// loses its record. Only the deadline rolls back a trial whose config runs.
func decideTrial(ev trialEvent, r trialRecord, st trialState, slotErr error, now time.Time) trialDecision {
	if ev == trialConfirming {
		return decideConfirmation(r, st, slotErr, now)
	}
	switch {
	case slotErr != nil && ev == trialExpired:
		return trialDecision{action: trialRetry, err: slotErr}
	case slotErr != nil && ev == trialChanging:
		return trialDecision{action: trialRefuse, refusal: refuseOnTrial, err: slotErr}
	case slotErr != nil:
		return trialDecision{action: trialArm, after: r.Deadline.Sub(now), err: slotErr}
	case st == trialEnded:
		return trialDecision{action: trialFinish}
	case st == trialLost:
		return trialDecision{action: trialDrop}
	case ev == trialExpired:
		return trialDecision{action: trialRollBack}
	case ev == trialChanging:
		return trialDecision{action: trialRefuse, refusal: refuseOnTrial}
	}
	return trialDecision{action: trialArm, after: r.Deadline.Sub(now)}
}

// decideConfirmation decides a confirmation of the trial r, as decideTrial does: a trial is
// confirmed while it runs its config, before its deadline or past it while its rollback failed
// without changing the node.
func decideConfirmation(r trialRecord, st trialState, slotErr error, now time.Time) trialDecision {
	refuse := func(why trialRefusal) trialDecision {
		return trialDecision{action: trialRefuse, refusal: why, err: slotErr}
	}
	switch {
	case !now.Before(r.Deadline) && r.Error == "":
		return refuse(refusePastDeadline)
	case r.Changed:
		return refuse(refuseRollbackChanged)
	case slotErr != nil:
		return refuse(refuseSlotUnreadable)
	case st != trialApplied:
		return refuse(refuseNotApplied)
	}
	return trialDecision{action: trialConfirm}
}

// confirmable reports whether a confirmation of r at now may go through as far as the record
// tells, so the node's health is worth checking.
func (r trialRecord) confirmable(now time.Time) bool {
	return (now.Before(r.Deadline) || r.Error != "") && !r.Changed
}
