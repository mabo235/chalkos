package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// disruptNode runs a disruption of the node. It holds the node with the policy's beforeReboot phase
// and hands it over with Request.HandOver. When that returns, it waits until the node is healthy
// with the image it ran before, in the same or a new boot. Then it passes the ready gates and
// releases the node.
//
// If a resumed run already handed the node over, disruptNode does not hold it again. It calls
// HandOver again, which waits for the same interruption.
func (e *Engine) disruptNode(ctx context.Context, n *node) error {
	if old := e.req.Resume; old != nil {
		switch nr := resumedNode(old, n.name); {
		case nr == nil:
		case nr.State == Done:
			// The reason for a withdrawal is recorded before the release. It is therefore still
			// known if the interrupted run did not save its end.
			if old.Reason == ReasonNotHandedOver {
				e.mu.Lock()
				e.rec.Reason = old.Reason
				e.mu.Unlock()
			}
			e.say("%s: released before the run was resumed", n.name)
			return nil
		case handedOver(nr):
			t, err := e.handedOverTarget(n, nr)
			if err != nil {
				return err
			}
			n.held = nr.Held
			e.say("%s: was handed over before the run was resumed", n.name)
			return e.handBack(ctx, n, t)
		}
	}
	// Nothing interrupts the node before HandOver is called, so a failure until then releases it.
	st, err := e.holdBeforeReboot(ctx, n, true, atBeforeHandOver)
	if err != nil {
		return err
	}
	// The node must come back with the image it runs now, under the hold.
	running := st.GetBoot().GetRunning()
	t := bootTarget{image: statusview.BootImageName(running), root: running.GetRootHash()}
	// Record this before HandOver, as ensure-rebooted is recorded before Reboot. From here on the
	// node may be interrupted, so a stop keeps it held.
	if err := e.dispatch(ctx, n, HandedOver, "hand-over", &Expect{RootHash: hex.EncodeToString(t.root)}); err != nil {
		return e.notSent(ctx, n, err)
	}
	return e.handBack(ctx, n, t)
}

// notSent releases the node when the run ended with err after recording the hand-over but before
// calling HandOver. The record goes back to the hold, without the hand-over's image. A resume then
// holds the node again before it hands it over.
func (e *Engine) notSent(ctx context.Context, n *node, err error) error {
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		r.State, r.Step, r.Expect = Holding, "hold", nil
	}
	e.mu.Unlock()
	return e.compensate(ctx, n, compensate(e.failure(ctx, n, atBeforeHandOver)), err)
}

// handedOver reports whether the run recorded that it handed the node over. Such a record has the
// image the node must come back with, and releasing the node keeps it.
func handedOver(nr *NodeRecord) bool { return nr.Expect != nil && nr.Expect.RootHash != "" }

// handedOverTarget returns the boot to wait for when the resumed run already handed the node over.
// It is the image recorded in nr. If the node still runs that image, it gets the name that the plan
// read.
func (e *Engine) handedOverTarget(n *node, nr *NodeRecord) (bootTarget, error) {
	root, err := hex.DecodeString(nr.Expect.RootHash)
	if err != nil {
		return bootTarget{}, fmt.Errorf("%s: the run recorded the image it handed over as %q: %w", n.name, nr.Expect.RootHash, err)
	}
	image := &nodev1.BootImage{RootHash: root}
	if running := n.status.GetBoot().GetRunning(); bytes.Equal(running.GetRootHash(), root) {
		image = running
	}
	return bootTarget{image: statusview.BootImageName(image), root: root}, nil
}

// handBack calls HandOver for the held node, then waits for t's image in the same or a new boot,
// and releases the node. ErrNotHandedOver releases the node immediately. Any other error of
// HandOver keeps the node held, because the infrastructure may have interrupted it. So does a stop
// before the node is found ready.
func (e *Engine) handBack(ctx context.Context, n *node, t bootTarget) error {
	e.say("%s: handed over", n.name)
	n.handedOver = true
	switch err := e.req.HandOver(ctx, n.name); {
	case errors.Is(err, ErrNotHandedOver):
		// Releasing the node saves the record, including this reason.
		e.mu.Lock()
		e.rec.Reason = ReasonNotHandedOver
		e.mu.Unlock()
		if err := e.releaseHooks(ctx, n); err != nil {
			return n.stillHeld(err)
		}
		e.say("%s: not handed over; released", n.name)
		return nil
	case err != nil:
		return n.stillHeld(fmt.Errorf("%s: %w", n.name, err))
	}
	if err := e.mark(ctx, n, HandedOver, "ensure-returned"); err != nil {
		return n.stillHeld(err)
	}
	// t has no previous boot, so booted accepts both the same boot and a new one. The node is
	// released as after a reboot, even if no hold action held it.
	return e.release(ctx, n, t, true)
}
