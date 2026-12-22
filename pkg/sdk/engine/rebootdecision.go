package engine

import (
	"bytes"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

// upgradeAction is what an upgrade or a rollback does first with a node, depending on its status.
type upgradeAction int

const (
	// upgradeBootUnknown fails because the node cannot report its boot.
	upgradeBootUnknown upgradeAction = iota
	// upgradeFellBack records that the node fell back from the image earlier, and fails.
	upgradeFellBack
	// upgradeRuns does not reboot a node that already runs the image, whether it was found healthy
	// or not. It delivers the run's config. Until stage and until activate use it.
	upgradeRuns
	// upgradeRelease waits until a node that runs the image serves its cluster again, releases it
	// and delivers the run's config to it.
	upgradeRelease
	// upgradeAwaitHealthy is like upgradeRelease, for a boot that was not found healthy yet.
	upgradeAwaitHealthy
	// upgradeAwaitReboot waits for the reboot that the resumed run sent, because the node has not
	// gone down for it yet.
	upgradeAwaitReboot
	// upgradeInstall stages the image, activates it and reboots the node into it, as far as the
	// run's Until says.
	upgradeInstall
)

// upgradeDecision is the result of decideUpgrade. retry is set for the install of an image that the
// node fell back from before.
type upgradeDecision struct {
	action upgradeAction
	retry  bool
}

// decideUpgrade decides what an upgrade or a rollback does first with a node. boot is the node's
// boot status, target the root hash of the image, and until how far the run goes. With retryFailed,
// an image that the node fell back from is tried again. rebooted is the boot ID from before the
// reboot that the resumed run sent, or nil if it sent none.
func decideUpgrade(boot *nodev1.BootStatus, target []byte, until Until, retryFailed bool, rebooted *string) upgradeDecision {
	runs := bytes.Equal(boot.GetRunning().GetRootHash(), target)
	failed := bytes.Equal(boot.GetFailed().GetRootHash(), target)
	switch {
	case boot.GetError() != "":
		return upgradeDecision{action: upgradeBootUnknown}
	case failed && !retryFailed:
		return upgradeDecision{action: upgradeFellBack}
	case runs && until != UntilReboot:
		return upgradeDecision{action: upgradeRuns}
	case runs && boot.GetBlessed():
		// An earlier run may have stopped while the node did not serve its cluster. Release the
		// node only once it does.
		return upgradeDecision{action: upgradeRelease}
	case runs:
		return upgradeDecision{action: upgradeAwaitHealthy}
	case rebooted != nil && boot.GetBootId() == *rebooted && until == UntilReboot:
		return upgradeDecision{action: upgradeAwaitReboot}
	}
	return upgradeDecision{action: upgradeInstall, retry: failed}
}

// activation is how the reboot step makes the image boot next.
type activation int

const (
	// activationNone does nothing: the image already boots next, and the run did not send it again.
	activationNone activation = iota
	// activationActivate activates the staged image.
	activationActivate
	// activationStaged does nothing: a rollback's image is already set to boot next.
	activationStaged
	// activationRollBack makes the node boot its previous image next.
	activationRollBack
)

// decideActivation decides how to make the image with the root hash target boot next on a node with
// the boot status boot. rollback distinguishes a rollback from an upgrade. sent means that the run
// sent the node the image. stagedAlready means that the node's inactive slot has the image with the
// run's config.
func decideActivation(boot *nodev1.BootStatus, target []byte, rollback, sent, stagedAlready bool) activation {
	next := boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_ACTIVE && bytes.Equal(boot.GetStaged().GetRootHash(), target)
	switch {
	case !rollback && !sent && next:
		return activationNone
	case !rollback:
		return activationActivate
	case stagedAlready && boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_ACTIVE:
		return activationStaged
	}
	return activationRollBack
}

// activatesRefusedRollback reports whether to activate the image because the node refused the
// rollback with err. This happens after a stop undid the rollback's activation. The image with the
// root hash target then still has its staged name, as boot shows. The node refuses to roll back to
// such an image, but an activation makes it boot next.
func activatesRefusedRollback(err error, boot *nodev1.BootStatus, target []byte) bool {
	return connect.CodeOf(err) == connect.CodeFailedPrecondition && boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_STAGED && bytes.Equal(boot.GetStaged().GetRootHash(), target)
}

// rebootPoint is the point at which a node's reboot step, or a disruption's hand-over, failed or
// stopped.
type rebootPoint int

const (
	// atHold is during a gate or an action of the beforeReboot hold.
	atHold rebootPoint = iota
	// atUnderHold is before a reboot, while recording the hold or reading the node's status under
	// it.
	atUnderHold
	// atBeforeHandOver is before a disruption's hand-over, while recording the hold or the
	// hand-over or reading the node's status. Nothing that the run sent can interrupt the node yet.
	atBeforeHandOver
	// atActivation is during the activation of the image.
	atActivation
	// atDispatch is while recording the reboot, before its call.
	atDispatch
	// atReboot is during the reboot's call.
	atReboot
	// atWait is during the wait for the boot and the node's ready gates. It does not cover a boot
	// that fell back or settled unhealthy. Such a boot has already ended the wait with the node
	// held, so that an operator can look at it.
	atWait
)

// bootsNext says whether the image boots next on a node after its activation failed, according to
// the node's status.
type bootsNext int

const (
	// nextNot means that the image does not boot next.
	nextNot bootsNext = iota
	// nextUnknown means that the status could not be read or does not report the boot.
	nextUnknown
	// nextAnyway means that the image boots next despite the failure.
	nextAnyway
	// nextBooted means that the node restarted into the image before it answered.
	nextBooted
)

// rebootFailure is what the run knows of a node whose reboot step failed or stopped.
type rebootFailure struct {
	at rebootPoint
	// hold means that the run holds nodes for the reboot, and held that an action has held this
	// one. handedOver means that a disruption is about to hand the node over or has done so.
	hold, held, handedOver bool
	// stopping means that the run's context ended because of a stop, not because of a newer fence.
	stopping bool
	// activates means that the step makes the image boot next, as in an upgrade.
	activates bool
	// notSent is set at atReboot if the call did not leave the client.
	notSent bool
	// next says whether the image boots next after a failed activation.
	next bootsNext
}

// release says how to release a node after its reboot step failed.
type release int

const (
	// releaseNone does not release the node. If the run held it, it stays held and the error says
	// so.
	releaseNone release = iota
	// releaseAll runs the node's afterReboot actions and sets its record back to the step that
	// failed.
	releaseAll
	// releaseCompletion runs only the completion actions of afterReboot. It is for a hold with an
	// action that may have applied in part.
	releaseCompletion
)

// compensation is what the run does for a node whose reboot step failed or stopped, before it
// returns the error. If deactivate is set, it first undoes the image's activation. If that fails,
// the node stays held. It then releases the node as release says.
type compensation struct {
	deactivate bool
	release    release
}

// compensate decides what the run does for a node after the failure or stop f. It releases the node
// only if no later reboot outside the run can boot it into another image, and if no operator has to
// look at its boot. These cases release the node:
//
//   - A stop at any point before the reboot was sent. An activation is undone first.
//   - A failed activation after which the image does not boot next.
//   - A failed hold. Only the completion actions run.
//   - A failure or stop before a disruption hands the node over.
//
// A node that was handed over stays held after a stop, because its boot is not known to be healthy.
func compensate(f rebootFailure) compensation {
	var c compensation
	switch f.at {
	case atHold:
		// The action that failed may have applied in part, so the phase's completion actions run.
		// After a stop, all release actions run.
		if f.held && !f.stopping {
			return compensation{release: releaseCompletion}
		}
	case atBeforeHandOver:
		if f.held {
			return compensation{release: releaseAll}
		}
		return c
	case atActivation:
		// If the answer of the activation was lost, or it failed after its rename, the image may
		// boot next. A released node would then boot it at a later reboot without a hold.
		if f.hold && f.held && f.next == nextNot {
			return compensation{release: releaseAll}
		}
		return c
	case atReboot:
		if !f.notSent || !f.stopping {
			return c
		}
		c.deactivate = f.activates && f.held
	case atDispatch:
		c.deactivate = f.activates && f.held && f.stopping
	}
	if f.held && f.stopping && !f.handedOver {
		c.release = releaseAll
	}
	return c
}

// nextAfterActivation reports whether t's image boots next on a node whose activation failed. st is
// the node's status, or serr is the error of reading it. With nextUnknown, the returned error says
// why the status does not tell.
func nextAfterActivation(st *nodev1.StatusResponse, serr error, t bootTarget) (bootsNext, error) {
	if serr == nil {
		switch boot := st.GetBoot(); {
		case boot == nil:
			serr = errors.New("it reports no boot")
		case boot.GetError() != "":
			serr = fmt.Errorf("its boot is unknown: %s", boot.GetError())
		}
	}
	if serr != nil {
		return nextUnknown, serr
	}
	boot := st.GetBoot()
	switch {
	case boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_ACTIVE && bytes.Equal(boot.GetStaged().GetRootHash(), t.root):
		return nextAnyway, nil
	// The node restarted into the image before it answered. That boot was not found healthy.
	case !t.same && bytes.Equal(boot.GetRunning().GetRootHash(), t.root):
		return nextBooted, nil
	}
	return nextNot, nil
}
