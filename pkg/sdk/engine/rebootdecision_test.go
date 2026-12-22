package engine

import (
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

// TestDecideUpgrade covers what an upgrade does first with a node. This depends on the node's boot,
// the run's Until, whether it retries a failed image, and the reboot that a resumed run sent.
func TestDecideUpgrade(t *testing.T) {
	target := root(2)
	before := "7"
	runs := &nodev1.BootStatus{Running: bootImage(target), BootId: "8"}
	blessed := &nodev1.BootStatus{Running: bootImage(target), BootId: "8", Blessed: true}
	old := &nodev1.BootStatus{Running: bootImage(root(1)), BootId: "7", Blessed: true}
	failed := &nodev1.BootStatus{Running: bootImage(root(1)), Failed: bootImage(target), BootId: "7", Blessed: true}
	for _, c := range []struct {
		name     string
		boot     *nodev1.BootStatus
		until    Until
		retry    bool
		rebooted *string
		want     upgradeDecision
	}{
		{"boot unknown", &nodev1.BootStatus{Error: "unreadable"}, UntilReboot, false, nil, upgradeDecision{action: upgradeBootUnknown}},
		{"fell back", failed, UntilReboot, false, nil, upgradeDecision{action: upgradeFellBack}},
		{"fell back, retried", failed, UntilReboot, true, nil, upgradeDecision{action: upgradeInstall, retry: true}},
		{"runs, until stage", runs, UntilStage, false, nil, upgradeDecision{action: upgradeRuns}},
		{"runs, until activate", blessed, UntilActivate, false, nil, upgradeDecision{action: upgradeRuns}},
		{"runs, found healthy", blessed, UntilReboot, false, nil, upgradeDecision{action: upgradeRelease}},
		{"runs, not found healthy yet", runs, UntilReboot, false, nil, upgradeDecision{action: upgradeAwaitHealthy}},
		{"rebooted, not down yet", old, UntilReboot, false, &before, upgradeDecision{action: upgradeAwaitReboot}},
		{"rebooted, until activate", old, UntilActivate, false, &before, upgradeDecision{action: upgradeInstall}},
		{"rebooted, in another boot", &nodev1.BootStatus{Running: bootImage(root(1)), BootId: "9"}, UntilReboot, false, &before, upgradeDecision{action: upgradeInstall}},
		{"runs another image", old, UntilReboot, false, nil, upgradeDecision{action: upgradeInstall}},
	} {
		if got := decideUpgrade(c.boot, target, c.until, c.retry, c.rebooted); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestDecideActivation covers how an upgrade and a rollback make the image boot next.
func TestDecideActivation(t *testing.T) {
	target := root(2)
	active := &nodev1.BootStatus{Staged: bootImage(target), StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE}
	staged := &nodev1.BootStatus{Staged: bootImage(target), StagedState: nodev1.SlotState_SLOT_STATE_STAGED}
	otherActive := &nodev1.BootStatus{Staged: bootImage(root(3)), StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE}
	for _, c := range []struct {
		name                          string
		boot                          *nodev1.BootStatus
		rollback, sent, stagedAlready bool
		want                          activation
	}{
		{"upgrade, boots next already", active, false, false, true, activationNone},
		{"upgrade, sent again", active, false, true, true, activationActivate},
		{"upgrade, staged", staged, false, false, true, activationActivate},
		{"upgrade, another image boots next", otherActive, false, false, false, activationActivate},
		{"rollback, staged to boot next", active, true, false, true, activationStaged},
		{"rollback, staged under its staged name", staged, true, false, true, activationRollBack},
		{"rollback, not staged", otherActive, true, false, false, activationRollBack},
	} {
		if got := decideActivation(c.boot, target, c.rollback, c.sent, c.stagedAlready); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	refused := connect.NewError(connect.CodeFailedPrecondition, "the image is not the previous one")
	for _, c := range []struct {
		name string
		err  error
		boot *nodev1.BootStatus
		want bool
	}{
		{"refused, staged", refused, staged, true},
		{"refused, active", refused, active, false},
		{"refused, another image", refused, &nodev1.BootStatus{Staged: bootImage(root(3)), StagedState: nodev1.SlotState_SLOT_STATE_STAGED}, false},
		{"failed otherwise", connect.NewError(connect.CodeInternal, "io"), staged, false},
		{"passed", nil, staged, false},
	} {
		if got := activatesRefusedRollback(c.err, c.boot, target); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCompensate covers when a node whose reboot step failed or stopped is released, by which
// actions, and when the image's activation is undone first.
func TestCompensate(t *testing.T) {
	none, all, completion := compensation{}, compensation{release: releaseAll}, compensation{release: releaseCompletion}
	undoAll := compensation{deactivate: true, release: releaseAll}
	for _, c := range []struct {
		name string
		f    rebootFailure
		want compensation
	}{
		// Hold: if an action ran, a failure runs the completion actions and a stop runs the whole
		// release. A node that no action held is not released.
		{"hold fails before an action", rebootFailure{at: atHold}, none},
		{"hold fails after an action", rebootFailure{at: atHold, held: true}, completion},
		{"stop during the hold", rebootFailure{at: atHold, held: true, stopping: true}, all},
		{"stop before an action", rebootFailure{at: atHold, stopping: true}, none},

		// Under the hold, before a reboot: only a stop releases the node.
		{"under the hold", rebootFailure{at: atUnderHold, held: true}, none},
		{"under the hold, stop", rebootFailure{at: atUnderHold, held: true, stopping: true}, all},
		{"under the hold, not held", rebootFailure{at: atUnderHold, stopping: true}, none},

		// Before a hand-over: nothing can interrupt the node, so it is released.
		{"before the hand-over", rebootFailure{at: atBeforeHandOver, held: true}, all},
		{"before the hand-over, stop", rebootFailure{at: atBeforeHandOver, held: true, stopping: true}, all},
		{"before the hand-over, not held", rebootFailure{at: atBeforeHandOver}, none},

		// Failed activation: the node is released only if the image does not boot next.
		{"activation, not next", rebootFailure{at: atActivation, hold: true, held: true, activates: true}, all},
		{"activation, unknown", rebootFailure{at: atActivation, hold: true, held: true, activates: true, next: nextUnknown}, none},
		{"activation, boots next anyway", rebootFailure{at: atActivation, hold: true, held: true, activates: true, next: nextAnyway}, none},
		{"activation, booted", rebootFailure{at: atActivation, hold: true, held: true, activates: true, next: nextBooted}, none},
		{"activation, no hold", rebootFailure{at: atActivation, activates: true}, none},
		{"activation, held by none of its actions", rebootFailure{at: atActivation, hold: true, activates: true}, none},

		// A stop before the reboot was sent undoes the activation and then releases the node.
		{"dispatch, stop", rebootFailure{at: atDispatch, held: true, stopping: true, activates: true}, undoAll},
		{"dispatch, stop, nothing activated", rebootFailure{at: atDispatch, held: true, stopping: true}, all},
		{"dispatch, fenced", rebootFailure{at: atDispatch, held: true, activates: true}, none},
		{"reboot unsent, stop", rebootFailure{at: atReboot, held: true, stopping: true, activates: true, notSent: true}, undoAll},
		{"reboot unsent, no stop", rebootFailure{at: atReboot, held: true, activates: true, notSent: true}, none},
		{"reboot sent, stop", rebootFailure{at: atReboot, held: true, stopping: true, activates: true}, none},
		{"reboot failed", rebootFailure{at: atReboot, held: true, activates: true}, none},

		// Wait: a stop releases the node, unless a disruption handed it over.
		{"wait, stop", rebootFailure{at: atWait, held: true, stopping: true}, all},
		{"wait, timeout", rebootFailure{at: atWait, held: true}, none},
		{"wait, stop, handed over", rebootFailure{at: atWait, held: true, stopping: true, handedOver: true}, none},
		{"wait, stop, not held", rebootFailure{at: atWait, stopping: true}, none},
	} {
		if got := compensate(c.f); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestNextAfterActivation proves that the status after a failed activation shows whether the image
// boots next. If it does not, the error says why.
func TestNextAfterActivation(t *testing.T) {
	tg := bootTarget{image: "next", root: root(2)}
	status := func(b *nodev1.BootStatus) *nodev1.StatusResponse { return &nodev1.StatusResponse{Boot: b} }
	for _, c := range []struct {
		name string
		st   *nodev1.StatusResponse
		serr error
		t    bootTarget
		want bootsNext
		why  string
	}{
		{"unread", nil, errors.New("unreachable"), tg, nextUnknown, "unreachable"},
		{"no boot", status(nil), nil, tg, nextUnknown, "it reports no boot"},
		{"boot unknown", status(&nodev1.BootStatus{Error: "unreadable"}), nil, tg, nextUnknown, "its boot is unknown: unreadable"},
		{"boots next", status(&nodev1.BootStatus{Running: bootImage(root(1)), Staged: bootImage(root(2)), StagedState: nodev1.SlotState_SLOT_STATE_ACTIVE}), nil, tg, nextAnyway, ""},
		{"booted", status(&nodev1.BootStatus{Running: bootImage(root(2)), Staged: bootImage(root(1)), StagedState: nodev1.SlotState_SLOT_STATE_STAGED}), nil, tg, nextBooted, ""},
		{"booted, the same image", status(&nodev1.BootStatus{Running: bootImage(root(2))}), nil, bootTarget{image: "next", root: root(2), same: true}, nextNot, ""},
		{"staged", status(&nodev1.BootStatus{Running: bootImage(root(1)), Staged: bootImage(root(2)), StagedState: nodev1.SlotState_SLOT_STATE_STAGED}), nil, tg, nextNot, ""},
	} {
		got, why := nextAfterActivation(c.st, c.serr, c.t)
		if got != c.want || fmt.Sprint(why) != map[bool]string{true: "<nil>", false: c.why}[c.why == ""] {
			t.Errorf("%s: %v, %v, want %v, %q", c.name, got, why, c.want, c.why)
		}
	}
}
