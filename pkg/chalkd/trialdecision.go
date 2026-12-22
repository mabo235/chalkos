package chalkd

import "time"

// trialEvent is an event that makes chalkd decide about an open trial.
type trialEvent int

const (
	// trialDelivered: the trial's delivery ended, successfully or not.
	trialDelivered trialEvent = iota
	// trialStarted: chalkd started with the trial open.
	trialStarted
	// trialExpired: the trial's deadline fired, or the retry of its rollback.
	trialExpired
	// trialConfirming: a client asked to confirm the trial.
	trialConfirming
	// trialChanging: another change of the node wants to go ahead.
	trialChanging
)

// trialAction is what chalkd does with an open trial.
type trialAction int

const (
	// trialArm arms the deadline to fire after trialDecision.after. The trial stays open.
	trialArm trialAction = iota
	// trialRetry records trialDecision.err as a failed rollback that did not change the node, and
	// arms the deadline to try again.
	trialRetry
	// trialFinish delivers the config from before the trial again, then removes the record.
	trialFinish
	// trialDrop removes the record of a lost trial and does not change the node.
	trialDrop
	// trialRollBack rolls back to the config from before the trial, then removes the record.
	trialRollBack
	// trialConfirm removes the record and writes what the trial's delivery held back.
	trialConfirm
	// trialRefuse refuses the request, with trialDecision.refusal as the reason. The trial does not
	// change.
	trialRefuse
)

// trialRefusal is the reason a request is refused during a trial.
type trialRefusal int

const (
	// refuseOnTrial: a change has to wait until the trial is confirmed or rolled back.
	refuseOnTrial trialRefusal = iota
	// refusePastDeadline: the deadline has passed, and no rollback has failed yet.
	refusePastDeadline
	// refuseRollbackChanged: a rollback failed after it changed the node. Only a retry or a
	// rollback on request can finish it.
	refuseRollbackChanged
	// refuseSlotUnreadable: the slot cannot be read, so it is unknown what the node runs.
	refuseSlotUnreadable
	// refuseNotApplied: the slot does not run the config on trial, or its previous config is not
	// the one from before the trial.
	refuseNotApplied
)

// trialDecision is what chalkd does with an open trial, and why.
type trialDecision struct {
	action  trialAction
	refusal trialRefusal
	// after is the time until the deadline, for trialArm. It is zero or negative if the deadline
	// has passed.
	after time.Duration
	// err is the error from reading the trial's slot, if the decision is based on it.
	err error
}

// decideTrial decides what to do with the open trial r after the event ev at the time now. st is
// the state of the trial's slot, and slotErr is set if the slot could not be read. decideTrial
// reads and writes nothing. The caller holds the locks, has checked that the event is about r, and
// carries out the decision.
//
//   - If the slot cannot be read, the deadline is armed and changes are refused. At the deadline,
//     the failure is recorded and tried again.
//   - If the slot runs the config from before the trial, that config is delivered again to finish
//     the trial.
//   - If the trial is lost, its record is removed.
//   - If the slot runs the config on trial, only the deadline rolls it back.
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

// decideConfirmation is the part of decideTrial for a confirmation of the trial r. The slot must
// run the config on trial. The deadline must not have passed, unless the rollback failed without
// changing the node.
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

// confirmable reports whether the record allows a confirmation at now. If it does not, there is no
// need to check the node's health.
func (r trialRecord) confirmable(now time.Time) bool {
	return (now.Before(r.Deadline) || r.Error != "") && !r.Changed
}
