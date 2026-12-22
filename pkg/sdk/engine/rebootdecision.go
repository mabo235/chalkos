package engine

import (
	"bytes"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

// upgradeAction is what an upgrade or a rollback does with a node first, as its status says.
type upgradeAction int

const (
	// upgradeBootUnknown fails: the node cannot tell its boot.
	upgradeBootUnknown upgradeAction = iota
	// upgradeFellBack records that the node fell back from the image before, and fails.
	upgradeFellBack
	// upgradeRuns leaves the node as it runs the image, found healthy or not, and delivers it
	// the run's config, as until stage and until activate do.
	upgradeRuns
	// upgradeRelease waits until the node that runs the image serves its cluster again,
	// releases it and delivers it the run's config.
	upgradeRelease
	// upgradeAwaitHealthy is upgradeRelease of a boot not yet found healthy.
	upgradeAwaitHealthy
	// upgradeAwaitReboot waits for the reboot the resumed run sent, which the node has not gone
	// down for yet.
	upgradeAwaitReboot
	// upgradeInstall stages the image, activates it and reboots the node into it, as far as the
	// run's Until says.
	upgradeInstall
)

// upgradeDecision is what decideUpgrade decides; retry is set for an install of an image the
// node fell back from before.
type upgradeDecision struct {
	action upgradeAction
	retry  bool
}

// decideUpgrade decides what an upgrade or a rollback does first with a node whose boot is as
// boot says, for the image of the root hash target, as far as until, retrying an image the node
// fell back from with retryFailed. rebooted is the boot ID before the reboot the resumed run sent
// the node; nil when it sent none.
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
		// An earlier run may have stopped while the node did not serve its cluster; it is released
		// only once it does.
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
	// activationNone: the image boots next already, and the run did not send it again.
	activationNone activation = iota
	// activationActivate activates the staged image.
	activationActivate
	// activationStaged: a rollback's image is staged to boot next already.
	activationStaged
	// activationRollBack has the node boot its previous image next.
	activationRollBack
)

// decideActivation decides how the image of the root hash target comes to boot next on a node
// whose boot is as boot says: a rollback's or an upgrade's, whose image the run sent the node
// with sent, and which the node has in its inactive slot with the run's config with stagedAlready.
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

// activatesRefusedRollback reports whether a rollback the node refused with err is made by an
// activation instead: a stop that undid the rollback's activation left its image, of the root
// hash target, under its staged name, as boot says, which a rollback refuses and an activation
// makes boot next.
func activatesRefusedRollback(err error, boot *nodev1.BootStatus, target []byte) bool {
	return connect.CodeOf(err) == connect.CodeFailedPrecondition && boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_STAGED && bytes.Equal(boot.GetStaged().GetRootHash(), target)
}

// rebootPoint is where the reboot step of a node, or a disruption's hand-over, failed or stopped.
type rebootPoint int

const (
	// atHold: a gate or an action of the beforeReboot hold.
	atHold rebootPoint = iota
	// atUnderHold: the record of the hold, or the node's status under it, before a reboot.
	atUnderHold
	// atBeforeHandOver: the same before a disruption's hand-over, or the hand-over's record:
	// nothing the run sent can interrupt the node yet.
	atBeforeHandOver
	// atActivation: the activation of the image.
	atActivation
	// atDispatch: the record of the reboot, before its call.
	atDispatch
	// atReboot: the reboot's call.
	atReboot
	// atWait: the wait for the boot and the node's ready gates. A boot that fell back or settled
	// unhealthy ends the wait with the node held, for an operator to look at, before it gets here.
	atWait
)

// bootsNext is whether the image boots next on a node whose activation failed, as the node's
// status says once the activation failed.
type bootsNext int

const (
	// nextNot: the image does not boot next.
	nextNot bootsNext = iota
	// nextUnknown: the status could not be read, or cannot tell the boot.
	nextUnknown
	// nextAnyway: the image boots next all the same.
	nextAnyway
	// nextBooted: the node restarted into the image before it answered.
	nextBooted
)

// rebootFailure is what the run knows of a node when its reboot step failed or stopped at a
// point.
type rebootFailure struct {
	at rebootPoint
	// hold is set when the run holds the node for the reboot, held once an action held it, and
	// handedOver once a disruption is about to hand it over or did.
	hold, held, handedOver bool
	// stopping is set when the run's context ended for a stop, not for a newer fence.
	stopping bool
	// activates is set when the step makes the image boot next, as an upgrade's does.
	activates bool
	// notSent is set at atReboot when the call did not leave the client.
	notSent bool
	// next is whether the image boots next after a failed activation.
	next bootsNext
}

// release is what releases a node after its reboot step failed.
type release int

const (
	// releaseNone leaves the node as it stands: held, and its error says so, if the run held it.
	releaseNone release = iota
	// releaseAll runs its afterReboot actions and records it at the failed step again.
	releaseAll
	// releaseCompletion runs the afterReboot completion actions alone, for a hold an action of
	// which may have applied part way.
	releaseCompletion
)

// compensation is what the run owes a node whose reboot step failed or stopped, before it
// returns the error: deactivate undoes the image's activation first, which, when it fails, leaves
// the node held; release then releases it.
type compensation struct {
	deactivate bool
	release    release
}

// compensate decides what the run owes a node whose reboot step failed or stopped as f says. A
// node is released when nothing the run sent can boot it into another image at a reboot nothing
// holds it for, and its boot is not one an operator must look at: after a stop at any point
// before its reboot was sent, once an activation is undone; after a failed activation that left
// the image not to boot next; after a failed hold, through its completion actions; and before a
// disruption hands it over. A node handed over stays held after a stop, as its boot is not known
// healthy.
func compensate(f rebootFailure) compensation {
	var c compensation
	switch f.at {
	case atHold:
		// A failure after an action ran gets the phase's completion actions, as the action may
		// have applied part way; a stop releases what ran.
		if f.held && !f.stopping {
			return compensation{release: releaseCompletion}
		}
	case atBeforeHandOver:
		if f.held {
			return compensation{release: releaseAll}
		}
		return c
	case atActivation:
		// An activation whose answer was lost, or that failed after its rename, may have made the
		// image boot next: released, the node would boot it at a reboot nothing holds it for.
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

// nextAfterActivation is whether the image of t boots next on a node whose activation failed, as
// its status st says, or serr, why it could not be read; with nextUnknown, why the status cannot
// tell.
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
	// The node restarted into the image before it answered: its boot was not found healthy.
	case !t.same && bytes.Equal(boot.GetRunning().GetRootHash(), t.root):
		return nextBooted, nil
	}
	return nextNot, nil
}
