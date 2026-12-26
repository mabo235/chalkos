package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// target returns the image the node gets, as its name for messages and its root hash. This is the
// image to install, or the one that a rollback boots.
func (e *Engine) target(n *node) (string, []byte) {
	if e.req.Kind == KindRollback {
		img := e.rollbackTo.of(n.name)
		return statusview.BootImageName(img), img.GetRootHash()
	}
	return n.image.Name(), n.image.Header().GetRootHash()
}

// upgradeNode takes one node as far as the run's Until says, and continues from the state that the
// node reports:
//
//   - A node that runs the image and was found healthy is released once it serves its cluster
//     again.
//   - A node that booted the image but was not found healthy yet is waited for.
//   - An image that is already staged or active is not sent again.
//
// The node's policy holds it before the reboot and releases it afterwards. Images are compared by
// the root hash of their store.
func (e *Engine) upgradeNode(ctx context.Context, n *node) error {
	image, target := e.target(n)
	o, err := e.Observe(ctx, n.name, !e.req.Recover)
	if err != nil {
		return err
	}
	st := o.Status
	boot := st.GetBoot()
	var rebooted *string
	if n.rebooted != nil {
		rebooted = &n.rebooted.before
	}
	d := decideUpgrade(boot, target, e.req.Until, e.req.RetryFailed, rebooted)
	switch d.action {
	case upgradeBootUnknown:
		return fmt.Errorf("%s: its boot is unknown: %s", n.name, boot.GetError())
	case upgradeFellBack:
		err := e.rolledBack(n, boot)
		if merr := e.mark(ctx, n, FellBack, "ensure-booted"); merr != nil {
			return fmt.Errorf("%w; %w", err, merr)
		}
		return err
	case upgradeRuns:
		// Until stage and until activate do not reboot the node, whether it was found healthy or
		// not. Until activate still gives it the run's config.
		e.say("%s: runs %s", n.name, image)
		return e.deliverInstalled(ctx, n)
	case upgradeRelease:
	case upgradeAwaitHealthy:
		e.say("%s: booted %s; waiting for it to be found healthy", n.name, image)
	case upgradeAwaitReboot:
		// The node answered the resumed run's reboot but has not gone down for it yet.
		return e.awaitReboot(ctx, n, !e.req.Recover)
	case upgradeInstall:
		if d.retry {
			e.say("%s: fell back from %s before; trying it again", n.name, image)
		}
		if err := e.change(ctx); err != nil {
			return err
		}
		sent, err := e.stage(ctx, n, st)
		if err != nil {
			return err
		}
		switch e.req.Until {
		case UntilStage:
			return nil
		case UntilActivate:
			return e.activate(ctx, n, st, sent)
		}
		// A run with holds makes the image boot next only once the node's policy holds the node. It
		// uses the status that the node reports then.
		return e.reboot(ctx, n, !e.req.Recover, func(st *nodev1.StatusResponse) (bootTarget, func() error) {
			return bootOf(image, target, st), func() error { return e.activate(ctx, n, st, sent) }
		})
	}
	// A node that runs the image gets the run's config once it serves its cluster again.
	if err := e.release(ctx, n, bootTarget{image: image, root: target}, !e.req.Recover); err != nil {
		return err
	}
	return e.deliverInstalled(ctx, n)
}

// rebootNode reboots the node into the image that it reports to boot next once it is held. This is
// the image that an upgrade or a rollback activated, or else the one it runs.
func (e *Engine) rebootNode(ctx context.Context, n *node) error {
	// Do not reboot a node again that the resumed run already rebooted and released.
	if old := e.req.Resume; old != nil {
		if nr := resumedNode(old, n.name); nr != nil && nr.State == Done {
			e.say("%s: rebooted before the run was resumed", n.name)
			return nil
		}
	}
	if n.rebooted != nil {
		return e.awaitReboot(ctx, n, !e.req.NoHold)
	}
	return e.reboot(ctx, n, !e.req.NoHold, func(st *nodev1.StatusResponse) (bootTarget, func() error) {
		boot := st.GetBoot()
		next := boot.GetRunning()
		if boot.GetStagedState() == nodev1.SlotState_SLOT_STATE_ACTIVE {
			next = boot.GetStaged()
		}
		return bootOf(statusview.BootImageName(next), next.GetRootHash(), st), nil
	})
}

// awaitReboot waits for the boot after the reboot that the resumed run sent to the node. It does
// not hold or reboot the node again. It then releases the node, unless hold is false.
func (e *Engine) awaitReboot(ctx context.Context, n *node, hold bool) error {
	e.say("%s: was sent its reboot before the run was resumed; waiting for it to boot %s", n.name, n.rebooted.image)
	if err := e.mark(ctx, n, Rebooting, "ensure-booted"); err != nil {
		return n.stillHeld(err)
	}
	return e.release(ctx, n, *n.rebooted, hold)
}

// stage stages the image on the node and reports whether it sent it. It does not send an image that
// the node already has staged or active with the run's config. A rollback stages nothing, because
// its image is already in the node's inactive slot.
func (e *Engine) stage(ctx context.Context, n *node, st *nodev1.StatusResponse) (bool, error) {
	if e.req.Kind == KindRollback {
		return false, nil
	}
	// An image that is already staged or active is sent again only for its config. The node finds
	// the image in its inactive slot and replaces the config that it keeps for it.
	if e.stagedAlready(n, st) {
		image, _ := e.target(n)
		e.say("%s: %s is installed already", n.name, image)
		return false, nil
	}
	return true, e.install(ctx, n)
}

// activate makes the image boot next on the node. It does nothing if the node's status said that
// the image already boots next and the run did not send it again. For a rollback, the node's
// rollback call makes the image boot next.
func (e *Engine) activate(ctx context.Context, n *node, st *nodev1.StatusResponse, sent bool) error {
	image, target := e.target(n)
	boot := st.GetBoot()
	switch decideActivation(boot, target, e.req.Kind == KindRollback, sent, e.stagedAlready(n, st)) {
	case activationNone:
		e.say("%s: %s boots next already", n.name, image)
		return nil
	case activationActivate:
		return e.activateStaged(ctx, n, image, target)
	case activationStaged:
		// A rollback stages its image without tries if the boot that the node runs was not found
		// healthy.
		n.uncounted = !boot.GetBlessed()
		e.say("%s: %s is staged already", n.name, image)
		return nil
	}
	err := e.reactivate(ctx, n)
	if activatesRefusedRollback(err, boot, target) {
		return e.activateStaged(ctx, n, image, target)
	}
	return err
}

// activateStaged makes the staged image with the root hash target boot next on the node. image is
// its name for messages. If the node answers that it already runs the image, it gets the run's
// config.
func (e *Engine) activateStaged(ctx context.Context, n *node, image string, target []byte) error {
	if err := e.dispatch(ctx, n, Activating, "ensure-activated", &Expect{RootHash: hex.EncodeToString(target)}); err != nil {
		return err
	}
	var resp *nodev1.ActivateImageResponse
	if err := e.call(ctx, n.name, flavor.Fetch(&resp, func(conn *client.Conn) (*nodev1.ActivateImageResponse, error) {
		return conn.ActivateImage(client.Unbounded(ctx), &nodev1.ActivateImageRequest{RootHash: target})
	})); err != nil {
		return err
	}
	e.say("%s", ActivatedLine(n.name, image, resp))
	if resp.AlreadyInstalled {
		return e.deliverInstalled(ctx, n)
	}
	return nil
}

// ActivatedLine describes what the activation of the image did on the node, according to resp.
func ActivatedLine(name, image string, resp *nodev1.ActivateImageResponse) string {
	switch {
	case resp.AlreadyInstalled:
		return fmt.Sprintf("%s: runs %s already", name, image)
	case resp.AlreadyActive:
		return fmt.Sprintf("%s: %s boots next already, as %s", name, image, resp.Entry)
	}
	return fmt.Sprintf("%s: activated %s, which boots next as %s", name, image, resp.Entry)
}

// stagedAlready reports whether the node's inactive slot has the image, staged or active, with the
// run's config. The image is then not sent again.
func (e *Engine) stagedAlready(n *node, st *nodev1.StatusResponse) bool {
	d := e.Delivery(n.name)
	_, target := e.target(n)
	return bytes.Equal(st.GetBoot().GetStaged().GetRootHash(), target) && (d == nil || st.GetStagedConfigVersion() == d.Version)
}

// Sends reports whether the run sends the node its image, given its status st. A front end asks for
// a fallback secret and shows the config only for nodes that get their image.
func (e *Engine) Sends(name string, st *nodev1.StatusResponse) bool {
	// A rollback boots the image that the node already has, with the config it keeps for it.
	if e.req.Kind == KindRollback {
		return false
	}
	n := e.nodes[name]
	boot := st.GetBoot()
	_, target := e.target(n)
	switch {
	case boot.GetError() != "", bytes.Equal(boot.GetRunning().GetRootHash(), target):
		return false
	case bytes.Equal(boot.GetFailed().GetRootHash(), target) && !e.req.RetryFailed:
		return false
	}
	return !e.stagedAlready(n, st)
}

// DeliversLive reports whether the run delivers the config of the node called name to its running
// image, given its status st. An upgrade does so, unless it stops at staging, if the node already
// runs its image with another config. A front end also asks for a fallback secret for such a node.
func (e *Engine) DeliversLive(name string, st *nodev1.StatusResponse) bool {
	n, d := e.nodes[name], e.Delivery(name)
	if e.req.Kind != KindUpgrade || e.req.Until == UntilStage || n == nil || d == nil {
		return false
	}
	_, target := e.target(n)
	return bytes.Equal(st.GetBoot().GetRunning().GetRootHash(), target) && st.GetConfigVersion() != d.Version
}

// install sends the node its image and config. It includes the fallback secret in case the config
// adds an encrypted volume, which the node creates before the image boots. The node only stages the
// image, and activate makes it boot next.
func (e *Engine) install(ctx context.Context, n *node) error {
	img := n.image
	parts := io.MultiReader()
	if ref := img.Source().GetOci().GetReference(); ref != "" {
		e.say("%s: installing %s, which it pulls from %s", n.name, img.Name(), ref)
	} else {
		e.say("%s: installing %s", n.name, img.Name())
		stream, done, err := img.Stream()
		if err != nil {
			return err
		}
		defer done()
		parts = stream
	}
	var resp *nodev1.UpgradeResponse
	err := e.call(ctx, n.name, func(conn *client.Conn) error {
		if e.FrontEnd != nil {
			if err := e.FrontEnd.BeforeStage(ctx, conn, n.name); err != nil {
				return err
			}
		}
		header := &nodev1.UpgradeHeader{Image: img.Header(), Source: img.Source(), StageOnly: true}
		if d := e.Delivery(n.name); d != nil {
			header.Config, header.FallbackSecret = d.Text, n.secret
		}
		if err := e.dispatch(ctx, n, Staging, "ensure-staged", &Expect{RootHash: hex.EncodeToString(img.Header().GetRootHash())}); err != nil {
			return err
		}
		stream, err := conn.Upgrade(ctx)
		if err != nil {
			return err
		}
		if err := stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: header}}); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		var progress func(uint64)
		if e.FrontEnd != nil {
			progress = e.FrontEnd.Progress(n.name, img.Size())
		}
		if err := SendChunks(parts, func(c *nodev1.ImageChunk) error {
			return stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Chunk{Chunk: c}})
		}, progress); err != nil {
			return err
		}
		res, err := stream.CloseAndReceive()
		if err != nil {
			return err
		}
		resp = res
		return nil
	})
	if err != nil {
		return err
	}
	switch {
	case resp.AlreadyInstalled:
		e.say("%s: runs %s already", n.name, img.Name())
		if err := e.deliverInstalled(ctx, n); err != nil {
			return err
		}
	case resp.AlreadyStaged && resp.Active:
		e.say("%s: %s boots next already, as %s; its config is replaced", n.name, img.Name(), resp.Entry)
	case resp.AlreadyStaged:
		e.say("%s: %s is staged already, as %s; its config is replaced", n.name, img.Name(), resp.Entry)
	default:
		e.say("%s: installed %s, staged as %s", n.name, img.Name(), resp.Entry)
	}
	if note := pendingOutcome(n.name, resp.Pending); note != "" {
		e.say("%s", note)
	}
	return e.mark(ctx, n, Staged, "ensure-staged")
}

// deliverInstalled delivers the run's config to a node that already runs the run's image and so did
// not get the config with it. It delivers if the node runs another config, and the node must then
// report the run's config.
//
// A node of a flavor with a descriptor passes its beforeDelivery phase before the delivery and its
// delivered gates after it. If it already runs the config, it only passes the delivered gates, so
// that a resume after they failed checks it again.
func (e *Engine) deliverInstalled(ctx context.Context, n *node) error {
	d := e.Delivery(n.name)
	// Until stage does not change what a node runs.
	if d == nil || e.req.Until == UntilStage {
		return nil
	}
	image, _ := e.target(n)
	var st *nodev1.StatusResponse
	if err := e.call(ctx, n.name, flavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
		return conn.Status(ctx, &nodev1.StatusRequest{})
	})); err != nil {
		return err
	}
	_, described := n.policy.(*descriptorPolicy)
	switch {
	case st.GetConfigVersion() != d.Version:
		e.say("%s: runs %s already, with config %s, not the %s the run gives it; delivering it", n.name, image, st.GetConfigVersion(), d.Version)
	case unfinished(st.GetConfigActivation(), d.Version):
		e.say("%s: runs %s already, with config %s, but its activation did not finish; delivering it again", n.name, image, d.Version)
	case described:
		return e.waitDelivered(ctx, n.name, e.deliveredUntil(n), nil)
	default:
		return nil
	}
	if err := e.change(ctx); err != nil {
		return err
	}
	if described {
		if err := e.holdAt(ctx, n, BeforeDelivery); err != nil {
			return err
		}
	}
	if err := e.dispatch(ctx, n, Delivering, "ensure-delivered", &Expect{Version: d.Version}); err != nil {
		return err
	}
	if err := e.call(ctx, n.name, func(conn *client.Conn) error {
		_, err := conn.ApplyConfig(client.Unbounded(ctx), &nodev1.ApplyConfigRequest{Config: d.Text, FallbackSecret: n.secret})
		if err != nil {
			return err
		}
		st, err = conn.Status(ctx, &nodev1.StatusRequest{})
		return err
	}); err != nil {
		return err
	}
	if st.GetConfigVersion() != d.Version {
		return fmt.Errorf("%s: runs config %s after the delivery of config %s", n.name, st.GetConfigVersion(), d.Version)
	}
	e.say("%s runs config %s", n.name, d.Version)
	if described {
		return e.waitDelivered(ctx, n.name, e.deliveredUntil(n), nil)
	}
	return nil
}

// pendingOutcome describes what the upgrade did with the node's pending config p: the image took
// it, the delivered config replaced it, or the node keeps it. It returns "" if there was none. p
// comes from the node's answer to the upgrade, because the node may reboot before its status can be
// read.
func pendingOutcome(name string, p *nodev1.PendingOutcome) string {
	switch p.GetFate() {
	case nodev1.PendingFate_PENDING_FATE_TAKEN:
		return fmt.Sprintf("%s: the image took the pending config %s, which it checked first", name, p.Version)
	case nodev1.PendingFate_PENDING_FATE_REPLACED:
		return fmt.Sprintf("%s: the cluster files' config replaced the pending config %s", name, p.Version)
	case nodev1.PendingFate_PENDING_FATE_KEPT:
		return fmt.Sprintf("%s: keeps the pending config %s for a later upgrade", name, p.Version)
	}
	return ""
}

// reactivate makes the node boot the rollback's image, its previous one, next.
func (e *Engine) reactivate(ctx context.Context, n *node) error {
	image, root := e.target(n)
	e.say("%s: rolling back to %s", n.name, image)
	if err := e.dispatch(ctx, n, Activating, "ensure-activated", &Expect{RootHash: hex.EncodeToString(root)}); err != nil {
		return err
	}
	var resp *nodev1.RollbackImageResponse
	if err := e.call(ctx, n.name, flavor.Fetch(&resp, func(conn *client.Conn) (*nodev1.RollbackImageResponse, error) {
		return conn.RollbackImage(client.Unbounded(ctx), &nodev1.RollbackImageRequest{RootHash: root})
	})); err != nil {
		return err
	}
	n.uncounted = !resp.AlreadyInstalled && !esp.Counted(resp.Entry)
	switch {
	case resp.AlreadyInstalled:
		e.say("%s: runs %s already", n.name, image)
	case resp.AlreadyStaged && n.uncounted:
		e.say("%s: %s is staged already, as %s, %s", n.name, image, resp.Entry, uncountedRollback)
	case resp.AlreadyStaged:
		e.say("%s: %s is staged already, as %s", n.name, image, resp.Entry)
	case n.uncounted:
		e.say("%s: %s boots next as %s, %s", n.name, image, resp.Entry, uncountedRollback)
	default:
		e.say("%s: %s boots next as %s", n.name, image, resp.Entry)
	}
	return nil
}

// uncountedRollback explains why a rollback's boot entry has no tries.
const uncountedRollback = "without boot counting: the boot the node runs was not found healthy, so the image before, found healthy once, is its known-good image again and is not fallen back from"

// FallbackObserved reports a fallback the run recorded or one observed on a held
// node after the run dispatched a reboot into target (the expected root hash in
// hex). A retry can still see the previous failed image until the boot ID changes.
// The caller supplies the target of this run and may pass nil for an unavailable boot.
func (n *NodeRecord) FallbackObserved(target string, boot *nodev1.BootStatus) bool {
	if n == nil {
		return false
	}
	if n.State == FellBack {
		return true
	}
	if !n.Held || n.Expect == nil || target == "" || n.Expect.RootHash != target {
		return false
	}
	before, now := n.Expect.NotBootID, boot.GetBootId()
	if before == "" || now == "" || now == before || boot.GetError() != "" {
		return false
	}
	return hex.EncodeToString(boot.GetFailed().GetRootHash()) == target
}

// rolledBack returns the error for a node that fell back from the image that an upgrade or a
// rollback booted. It includes what the failed boots logged. A node that serves a cluster stays
// held, so that an operator can look at it.
func (e *Engine) rolledBack(n *node, boot *nodev1.BootStatus) error {
	msg := fmt.Sprintf("%s: upgrade to %s failed: rolled back to %s", n.name, statusview.BootImageName(boot.Failed), statusview.BootImageName(boot.Running))
	if e.req.Kind == KindRollback {
		msg = fmt.Sprintf("%s: rollback to %s failed: it fell back to %s", n.name, statusview.BootImageName(boot.Failed), statusview.BootImageName(boot.Running))
	}
	return fellBackError(n, msg, boot)
}

// bootTarget is the boot that the reboot step waits for. image is the image's name for messages,
// and root is the root hash of its store. The boot must be a different one from the boot with the
// ID before.
type bootTarget struct {
	image string
	root  []byte
	// before is the boot ID in the node's status before its reboot. It distinguishes the new boot
	// from an earlier one of the same image. It is empty if the node has already booted, for
	// example because an earlier run rebooted it, or if its chalkd cannot read the ID.
	before string
	// same means that the node already ran this image before the reboot. Only a boot ID can then
	// tell the new boot from the previous one.
	same bool
}

// bootOf returns the target for the node's next boot into the image. st is the node's status before
// that boot.
func bootOf(image string, root []byte, st *nodev1.StatusResponse) bootTarget {
	boot := st.GetBoot()
	return bootTarget{image: image, root: root, before: boot.GetBootId(), same: bytes.Equal(boot.GetRunning().GetRootHash(), root)}
}

// runs reports whether the node runs the target's image from a blessed entry. This may still be the
// previous boot.
func (t bootTarget) runs(boot *nodev1.BootStatus) bool {
	return bytes.Equal(boot.GetRunning().GetRootHash(), t.root) && boot.GetBlessed()
}

// booted reports whether the node's boot is the one waited for. It must run the target and be a
// different boot from the previous one. This is decided by the boot ID if the previous one is
// known, and otherwise by the image. A reboot into the same image without a known previous boot ID
// is therefore never recognised.
func (t bootTarget) booted(boot *nodev1.BootStatus) bool {
	if !t.runs(boot) {
		return false
	}
	if t.before == "" {
		return !t.same
	}
	return boot.GetBootId() != "" && boot.GetBootId() != t.before
}

// reboot takes a node through its reboot:
//
//   - It holds the node, unless hold is false, and reads its status again.
//   - It calls next with that status, which returns the boot to wait for and a function that makes
//     it boot next, or nil.
//   - It activates the image, reboots the node, waits for the boot and releases the node.
//
// The image is activated only once the node is held. If the hold is refused, for example because
// etcd would lose its quorum, the image stays staged and no other reboot of the node boots it. A
// failed activation also leaves it staged and releases the node at once, unless the image boots
// next anyway.
func (e *Engine) reboot(ctx context.Context, n *node, hold bool, next func(st *nodev1.StatusResponse) (t bootTarget, activate func() error)) error {
	st, err := e.holdBeforeReboot(ctx, n, hold, atUnderHold)
	if err != nil {
		return err
	}
	t, activate := next(st)
	if activate != nil {
		if err := activate(); err != nil {
			if !hold {
				return err
			}
			// The node's status tells whether the image boots next despite the failure.
			var after *nodev1.StatusResponse
			serr := e.call(ctx, n.name, flavor.Fetch(&after, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
				return conn.Status(ctx, &nodev1.StatusRequest{})
			}))
			f := e.failure(ctx, n, atActivation)
			f.hold, f.activates = hold, true
			f.next, serr = nextAfterActivation(after, serr, t)
			if f.next != nextNot {
				return heldForActivation(n, t, err, f.next, serr)
			}
			return e.compensate(ctx, n, compensate(f), err)
		}
	}
	// If a stop kept the reboot from being sent, the node is released. The run's activation is
	// undone first, because the node would otherwise boot the image at a later reboot without a
	// hold.
	unsent := func(f rebootFailure, err error) error {
		f.activates = activate != nil
		c := compensate(f)
		if c.deactivate {
			if uerr := e.deactivate(ctx, n, st, t); uerr != nil {
				return n.stillHeld(fmt.Errorf("%w; %s: %s boots next and the run could not undo that: %w", err, n.name, t.image, uerr))
			}
		}
		return e.compensate(ctx, n, c, err)
	}
	if err := e.dispatch(ctx, n, Rebooting, "ensure-rebooted", &Expect{RootHash: hex.EncodeToString(t.root), NotBootID: t.before}); err != nil {
		return unsent(e.failure(ctx, n, atDispatch), err)
	}
	if err := e.call(ctx, n.name, func(conn *client.Conn) error {
		_, err := conn.Reboot(ctx, &nodev1.RebootRequest{})
		return err
	}); err != nil {
		f := e.failure(ctx, n, atReboot)
		f.notSent = client.NotSent(err)
		return unsent(f, err)
	}
	e.say("%s: rebooting into %s", n.name, t.image)
	if err := e.mark(ctx, n, Rebooting, "ensure-booted"); err != nil {
		return n.stillHeld(err)
	}
	return e.release(ctx, n, t, hold)
}

// holdBeforeReboot holds the node with its beforeReboot phase, unless hold is false. It then reads
// the node's status, which must include its boot. compensate decides what to undo after a failed
// hold, or after a later failure at the point under. The error says whether the node stays held.
func (e *Engine) holdBeforeReboot(ctx context.Context, n *node, hold bool, under rebootPoint) (*nodev1.StatusResponse, error) {
	undo := func(err error) error {
		return e.compensate(ctx, n, compensate(e.failure(ctx, n, under)), err)
	}
	if hold {
		if err := e.holdAt(ctx, n, BeforeReboot); err != nil {
			return nil, e.compensate(ctx, n, compensate(e.failure(ctx, n, atHold)), err)
		}
		if err := e.mark(ctx, n, Holding, "hold"); err != nil {
			return nil, undo(err)
		}
	}
	// Read the status under the hold, because the node may have changed since the plan, for example
	// by a reboot.
	var st *nodev1.StatusResponse
	if err := e.call(ctx, n.name, flavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
		return conn.Status(ctx, &nodev1.StatusRequest{})
	})); err != nil {
		return nil, undo(err)
	}
	// If the node cannot report its boot, there is no image to wait for.
	switch boot := st.GetBoot(); {
	case boot == nil:
		return nil, undo(fmt.Errorf("%s: it reports no boot", n.name))
	case boot.GetError() != "":
		return nil, undo(fmt.Errorf("%s: its boot is unknown: %s", n.name, boot.GetError()))
	}
	return st, nil
}

// deactivate undoes the activation of t's image, as a completion step. The node boots its running
// image next again, and its record says that t's image is staged. st is the status that the run
// read under the node's hold.
func (e *Engine) deactivate(ctx context.Context, n *node, st *nodev1.StatusResponse, t bootTarget) error {
	done, cancel, err := e.completing(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	running := st.GetBoot().GetRunning().GetRootHash()
	if err := e.dispatch(done, n, Activating, "ensure-deactivated", &Expect{RootHash: hex.EncodeToString(running)}); err != nil {
		return err
	}
	if err := e.call(done, n.name, func(conn *client.Conn) error {
		_, err := conn.DeactivateImage(done, &nodev1.DeactivateImageRequest{RootHash: t.root})
		return err
	}); err != nil {
		return err
	}
	e.say("%s: %s no longer boots next; it stays staged", n.name, t.image)
	return e.mark(done, n, Staged, "ensure-staged")
}

// failure returns what the run knows of the node when its reboot step failed or stopped at the
// given point.
func (e *Engine) failure(ctx context.Context, n *node, at rebootPoint) rebootFailure {
	return rebootFailure{at: at, held: n.held, handedOver: n.handedOver, stopping: stopping(ctx)}
}

// compensate releases the node as c.release says and returns err. If the node is not or cannot be
// released, it stays held and the error says so. The caller must handle c.deactivate.
func (e *Engine) compensate(ctx context.Context, n *node, c compensation, err error) error {
	switch c.release {
	case releaseAll:
		return e.releaseAfter(ctx, n, err)
	case releaseCompletion:
		return e.completeAfter(ctx, n, err)
	case releaseNone:
	}
	return n.stillHeld(err)
}

// releaseAfter releases the held node after its step failed with err. Once released, the node's
// record is set back to that step, so that it shows which one failed. If the release fails, the
// node stays held.
func (e *Engine) releaseAfter(ctx context.Context, n *node, err error) error {
	e.mu.Lock()
	var state NodeState
	var step string
	if r := e.nodeRecord(n.name); r != nil {
		state, step = r.State, r.Step
	}
	e.mu.Unlock()
	if rerr := e.releaseHooks(ctx, n); rerr != nil {
		return n.stillHeld(fmt.Errorf("%w; releasing it failed: %w", err, rerr))
	}
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil && step != "" {
		r.State, r.Step = state, step
	}
	e.mu.Unlock()
	return err
}

// applies reports whether the hook runs for nodes with the role.
func (h Hook) applies(role flavor.Role) bool { return h.When == nil || h.When(role) }

// applies reports whether the hook h of the phase p runs for the node. The hook's Applies decides
// if it is set, and otherwise its When with the node's role.
func (e *Engine) applies(ctx context.Context, n *node, p Phase, h Hook) (bool, error) {
	if h.Applies != nil {
		return h.Applies(ctx, e.execFor(n, p, h), n.name)
	}
	return h.applies(n.role), nil
}

// hold runs the phase's gates and then its actions for the node. Each gate is retried until the
// phase's timeout. Each action runs only while the run may still send something, and is retried
// while it asks for that. If the phase reruns its gates and an action ran, the gates run again. A
// node without a policy is not held.
//
// The record says Holding from before the first action, because gates do not change the node.
// Before a reboot, the node counts as held from its first action on. This action may apply in part
// and then fail, so a later stop or failure releases the node. A node for which no action ran is
// never released. The caller records the node as held once hold has passed.
//
// Each hold before a reboot increases the record's Holds, which is part of the names of its steps.
// It does not increase if the record says that the node is still held and its release has not
// started. A resume then continues the same hold.
//
// Before a delivery, the record says once the gates passed that the node's delivered actions must
// run.
func (e *Engine) hold(ctx context.Context, n *node, p Phase) error {
	if n.policy == nil {
		return nil
	}
	spec := n.policy.Phase(p)
	e.expectFrom(n, p)
	step := "hold"
	if p == BeforeDelivery {
		step = "hold-delivery"
	}
	if p == BeforeReboot {
		e.mu.Lock()
		// A hold is over once its release has started, even if the release did not finish.
		if r := e.nodeRecord(n.name); r != nil && (!r.Held || r.Step == "release") {
			r.Holds++
		}
		e.mu.Unlock()
	}
	if err := e.gates(ctx, n, p, spec); err != nil {
		if p == BeforeReboot && ctx.Err() == nil {
			e.mu.Lock()
			// A gate can fail before the first hold action. Only advance from staging or a fresh
			// start: on resume a release or a reboot may still be outstanding.
			if r := e.nodeRecord(n.name); r != nil && !r.Held && (r.Step == "" || r.Step == "ensure-staged") {
				r.Step = step
			}
			e.mu.Unlock()
		}
		return err
	}
	if p == BeforeDelivery {
		e.mu.Lock()
		if r := e.nodeRecord(n.name); r != nil && len(n.policy.Phase(Delivered).Actions) > 0 {
			r.Unreleased = true
		}
		e.mu.Unlock()
	}
	return e.phaseActions(ctx, n, p, Holding, step)
}

// phaseActions runs the phase's actions for the node. The record gets state and step before the
// first of them.
func (e *Engine) phaseActions(ctx context.Context, n *node, p Phase, state NodeState, step string) error {
	spec := n.policy.Phase(p)
	dispatched := false
	for _, h := range spec.Actions {
		if ok, err := e.applies(ctx, n, p, h); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		// The record marks the node as held before its first action, so that a resume continues the
		// hold.
		if !dispatched {
			held := n.held
			n.held = n.held || p == BeforeReboot
			if err := e.dispatch(ctx, n, state, step, nil); err != nil {
				n.held = held
				return err
			}
			dispatched = true
		} else if err := e.allowed(ctx); err != nil {
			return err
		}
		if err := e.runAction(ctx, n, p, h); err != nil {
			return err
		}
	}
	if spec.Rerun && dispatched {
		err := e.gates(ctx, n, p, spec)
		if gt, ok := errors.AsType[*gateTimeout](err); ok {
			gt.afterActions = true
		}
		return err
	}
	return nil
}

// gates runs the phase's gates that apply to the node. Each is retried until the phase's timeout,
// and after a poll.Later error only after its delay. With OnTimeoutPause, a gate's timeout returns
// a *gateTimeout, which pauses the run at the node's safe point.
func (e *Engine) gates(ctx context.Context, n *node, p Phase, spec PhaseSpec) error {
	for _, h := range spec.Gates {
		if ok, err := e.applies(ctx, n, p, h); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		x := e.execFor(n, p, h)
		denied := false
		err := poll.Until(ctx, "", cmp.Or(spec.Timeout, e.gateWait()), e.poll(), func(ctx context.Context) error {
			err := h.Run(ctx, x, n.name)
			_, denied = errors.AsType[poll.Permanent](err)
			return err
		})
		if err != nil && !denied && ctx.Err() == nil && spec.OnTimeout == OnTimeoutPause {
			return &gateTimeout{err: err, obs: gateAnswer(err)}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// runAction runs the action h of the phase p for the node, for at most the run's timeout. After a
// poll.Later error it runs the action again after the delay.
func (e *Engine) runAction(ctx context.Context, n *node, p Phase, h Hook) error {
	ctx, cancel := context.WithTimeout(ctx, e.timeout())
	defer cancel()
	x := e.execFor(n, p, h)
	return poll.UntilDone(ctx, "", e.poll(), func(ctx context.Context) error {
		err := h.Run(ctx, x, n.name)
		if _, later := errors.AsType[poll.Later](err); err == nil || later {
			return err
		}
		return poll.Permanent{Err: err}
	})
}

// releaseHooks releases the node with its afterReboot actions and records this. After a stop, it
// skips ordinary actions, but the completion actions still run, see completing. After a newer
// fence, none run. If a stop ends an ordinary action, its error is returned once the completion
// actions have released the node.
func (e *Engine) releaseHooks(ctx context.Context, n *node) error {
	return e.releaseActions(ctx, n, false)
}

// releaseActions does the work of releaseHooks. With completionOnly it runs only the completion
// actions.
func (e *Engine) releaseActions(ctx context.Context, n *node, completionOnly bool) error {
	if n.policy == nil {
		n.held = false
		return nil
	}
	e.expectFrom(n, AfterReboot)
	done, cancel, err := e.completing(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	// Keep the Expect of the reboot in the record. It tells a resume that the node rebooted.
	e.mu.Lock()
	var expect *Expect
	if r := e.nodeRecord(n.name); r != nil {
		expect = r.Expect
	}
	e.mu.Unlock()
	if err := e.dispatch(done, n, Releasing, "release", expect); err != nil {
		return err
	}
	var stopped error
	for _, h := range n.policy.Phase(AfterReboot).Actions {
		if !h.Completion && (ctx.Err() != nil || completionOnly) {
			continue
		}
		if ok, err := e.applies(done, n, AfterReboot, h); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		hctx := ctx
		if h.Completion {
			hctx = done
		}
		if err := e.allowed(hctx); err != nil {
			if !h.Completion && stopping(ctx) {
				stopped = cmp.Or(stopped, err)
				continue
			}
			return err
		}
		if err := e.runAction(hctx, n, AfterReboot, h); err != nil {
			if !h.Completion && stopping(ctx) {
				stopped = cmp.Or(stopped, err)
				continue
			}
			return err
		}
	}
	n.held = false
	return stopped
}

// completeAfter runs the completion actions of a node whose hold failed with err after an action
// ran. It then sets the node's record back to the step that failed. If the actions cannot release
// the node, it stays held.
func (e *Engine) completeAfter(ctx context.Context, n *node, err error) error {
	e.mu.Lock()
	var state NodeState
	var step string
	if r := e.nodeRecord(n.name); r != nil {
		state, step = r.State, r.Step
	}
	e.mu.Unlock()
	if rerr := e.releaseActions(ctx, n, true); rerr != nil {
		return n.stillHeld(fmt.Errorf("%w; releasing it failed: %w", err, rerr))
	}
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil && step != "" {
		r.State, r.Step = state, step
	}
	e.mu.Unlock()
	return err
}

// heldForActivation returns the error for a node that stays held after its activation failed with
// err. The reason is in next: t's image boots next or has booted, or the node's status could not
// tell because of serr.
func heldForActivation(n *node, t bootTarget, err error, next bootsNext, serr error) error {
	held := "it stays held"
	if n.member() {
		held = n.heldNote()
	}
	switch next {
	case nextAnyway:
		return fmt.Errorf("%w; %s boots next all the same, so %s: chalkctl node reboot %s boots it and releases the node", err, t.image, held, n.name)
	case nextBooted:
		return fmt.Errorf("%w; %s runs %s already, so %s: run the command again to wait for it and release it", err, n.name, t.image, held)
	}
	return fmt.Errorf("%w; %s, as its status, which tells whether %s boots next, cannot be read: %w", err, held, t.image, serr)
}

// release waits for a new boot of the target's image that was found healthy and serves its flavor's
// cluster again. It then releases the node through its policy, unless held is false. While the node
// is held, each error says that it stays held.
func (e *Engine) release(ctx context.Context, n *node, t bootTarget, held bool) error {
	n.held = held
	e.expectFrom(n, Ready)
	if err := e.waitReady(ctx, n, t); err != nil {
		return err
	}
	if err := e.mark(ctx, n, NodeReady, "ready"); err != nil {
		return n.stillHeld(err)
	}
	if !held {
		return nil
	}
	if err := e.releaseHooks(ctx, n); err != nil {
		return n.stillHeld(err)
	}
	return nil
}

// readyFailure is the error of a look that found a healthy boot whose ready gates did not pass. The
// wait's error then mentions the ready gate.
type readyFailure struct{ err error }

func (r readyFailure) Error() string { return r.err.Error() }
func (r readyFailure) Unwrap() error { return r.err }

// readyTimedOut is the error of a wait whose ready gates did not pass within the phase's timeout,
// with OnTimeoutPause. obs is the gates' last answer.
type readyTimedOut struct {
	err error
	obs HealthObservation
}

func (r *readyTimedOut) Error() string { return r.err.Error() }
func (r *readyTimedOut) Unwrap() error { return r.err }

// waitReady waits for the node's healthy boot of t with waitHealthy. If a ready gate times out in a
// phase that pauses on this, the run pauses there with the node held. The gates are asked again
// once the cluster's health has settled. When the pauses have lasted MaxPause, the run stops as
// Paused, and --resume waits for the node again.
func (e *Engine) waitReady(ctx context.Context, n *node, t bootTarget) error {
	where := fmt.Sprintf("at %s's ready gate", n.name)
	var since time.Time
	for {
		err := e.waitHealthy(ctx, n, t)
		rt, timedOut := errors.AsType[*readyTimedOut](err)
		if !timedOut {
			return err
		}
		if since.IsZero() {
			since = time.Now()
		}
		rt.obs.Since = since
		if err := e.pause(ctx, PausedGateTimeout, rt.obs, where, e.maxPause()-time.Since(since)); err != nil {
			return n.stillHeld(err)
		}
	}
}

// ready checks with the node's ready gates that it serves its flavor's cluster again. A
// descriptor's gates depend on the state of the node after the reboot, so the node is read again
// first.
func (e *Engine) ready(ctx context.Context, n *node) error {
	if n.policy == nil {
		return nil
	}
	if _, ok := n.policy.(*descriptorPolicy); ok && len(n.policy.Phase(Ready).Gates) > 0 {
		if _, err := e.Observe(ctx, n.name, true); err != nil {
			return err
		}
	}
	for _, h := range n.policy.Phase(Ready).Gates {
		if ok, err := e.applies(ctx, n, Ready, h); err != nil || !ok {
			if err != nil {
				return flavor.Named(n.name, err)
			}
			continue
		}
		if err := h.Run(ctx, e.execFor(n, Ready, h), n.name); err != nil {
			return flavor.Named(n.name, err)
		}
	}
	return nil
}

// waitHealthy waits for a healthy boot of t, other than the previous one, that serves the node's
// flavor. It fails early if the node fell back, or if its boot settled and stayed unhealthy for the
// grace period. Without t.before, an unhealthy boot does not end the wait before the timeout,
// because the previous boot's chalkd may still be answering. A reboot into the same image is then
// never recognised.
func (e *Engine) waitHealthy(ctx context.Context, n *node, t bootTarget) error {
	var fellBack, unhealthy error
	// checkHealth is set once a look has found the boot waited for. Only then is the node asked to
	// check its health, which runs its flavor's checks. Without a previous boot ID, a boot that
	// runs the target from a blessed entry is asked too, so that the wait can say why it is
	// unhealthy.
	var checkHealth bool
	// unhealthyFor measures how long the boot has been settled and unhealthy, up to the grace
	// period. A look that did not reach the node does not change it.
	unhealthyFor := poll.Sustained{Window: e.grace()}
	// unhealthyBoot is the ID of the boot that unhealthyFor measures. Each boot gets its own grace
	// period.
	var unhealthyBoot string
	// state is the last state that was printed. A line is printed only when it changes.
	var state string
	// readyFrom is when the ready gates were first asked for the boot readyBoot. The timeout of a
	// descriptor's Ready phase counts from it.
	var readyFrom time.Time
	var readyBoot string
	var readyTimeout time.Duration
	var readyPauses bool
	// lastAnswer is the ready gates' last answer, which a pause at the ready gate records. The look
	// at the timeout itself ends with a deadline error and not with an answer.
	var lastAnswer error
	if _, ok := n.policy.(*descriptorPolicy); ok {
		spec := n.policy.Phase(Ready)
		readyTimeout, readyPauses = spec.Timeout, spec.OnTimeout == OnTimeoutPause
	}
	look := func(ctx context.Context) error {
		var st *nodev1.StatusResponse
		// readyCheck is set once the boot is the one waited for and is healthy. The ready gates
		// then check, over their own connections, that the node serves its cluster.
		var readyCheck bool
		err := e.call(ctx, n.name, func(conn *client.Conn) error {
			status := func() error {
				s, err := conn.Status(ctx, &nodev1.StatusRequest{CheckHealth: checkHealth})
				if err == nil {
					st = s
				}
				return err
			}
			if err := status(); err != nil {
				return err
			}
			if !checkHealth && (t.booted(st.GetBoot()) || t.before == "" && t.runs(st.GetBoot())) {
				checkHealth = true
				if err := status(); err != nil {
					return err
				}
			}
			// Use the node's health check of this boot. blessed describes the boot entry, and is
			// true from the start for an uncounted boot, for example of an entry that was blessed
			// before.
			if boot := st.GetBoot(); t.booted(boot) && boot.GetHealth().GetHealthy() {
				readyCheck = true
			}
			return nil
		})
		if err != nil {
			return unreachable{err}
		}
		var notReady error
		if readyCheck {
			// Each boot gets the whole timeout.
			if readyFrom.IsZero() || st.GetBoot().GetBootId() != readyBoot {
				readyFrom, readyBoot = time.Now(), st.GetBoot().GetBootId()
			}
			// The phase's timeout limits each look at the gates. A pass after the timeout does not
			// count.
			rctx, cancel := ctx, context.CancelFunc(func() {})
			if readyTimeout > 0 {
				rctx, cancel = context.WithDeadline(ctx, readyFrom.Add(readyTimeout))
			}
			notReady = e.ready(rctx, n)
			cancel()
			if _, answered := errors.AsType[hookAnswer](notReady); answered {
				lastAnswer = notReady
			}
			if readyTimeout > 0 && !time.Now().Before(readyFrom.Add(readyTimeout)) {
				err := fmt.Errorf("its ready gates did not pass within %v: %w", readyTimeout, cmp.Or(notReady, errors.New("they passed after it")))
				if readyPauses && notReady != nil {
					return poll.Permanent{Err: &readyTimedOut{err: err, obs: gateAnswer(cmp.Or(lastAnswer, notReady))}}
				}
				return poll.Permanent{Err: readyFailure{err}}
			}
		}
		if readyCheck && notReady == nil {
			// The node may have booted again while the gates ran. Read its status again and judge
			// the boot that it reports now.
			before := st.GetBoot().GetBootId()
			if err := e.call(ctx, n.name, flavor.Fetch(&st, func(conn *client.Conn) (*nodev1.StatusResponse, error) {
				return conn.Status(ctx, &nodev1.StatusRequest{CheckHealth: true})
			})); err != nil {
				return unreachable{err}
			}
			if st.GetBoot().GetBootId() != before {
				notReady = errors.New("it booted again while its flavor checked it")
			}
		}
		boot := st.GetBoot()
		health := boot.GetHealth()
		switch settledUnhealthy := health.GetSettled() && !health.GetHealthy(); {
		case !settledUnhealthy:
			unhealthyFor.Reset()
		case boot.GetBootId() != unhealthyBoot:
			unhealthyFor.Reset()
			unhealthyBoot = boot.GetBootId()
		}
		switch {
		case t.before != "" && boot.GetBootId() == t.before:
			return errors.New("it did not reboot yet")
		case bytes.Equal(boot.GetFailed().GetRootHash(), t.root):
			fellBack = e.failed(n, boot)
			if err := e.mark(ctx, n, FellBack, "ensure-booted"); err != nil {
				fellBack = fmt.Errorf("%w; %w", fellBack, err)
			}
			return poll.Permanent{Err: fellBack}
		case t.before != "" && boot.GetBootId() == "":
			return errors.New("it reports no boot ID")
		case !bytes.Equal(boot.GetRunning().GetRootHash(), t.root):
			return fmt.Errorf("it runs %s", statusview.BootImageName(boot.GetRunning()))
		case !boot.GetBlessed():
			return errors.New("its boot was not found healthy yet")
		case health == nil:
			return errors.New("it reports no health of its boot")
		case !health.GetHealthy() && health.GetSettled():
			// The boot loader no longer counts a settled boot, and the node gave its flavor as much
			// time as a counted boot has. Waiting longer therefore changes little. A flavor's check
			// can still fail once, for example if etcd answers late, so the boot must stay
			// unhealthy for the grace period. A boot that may be the previous one does not end the
			// wait.
			if unhealthyFor.Holds() && t.before != "" {
				unhealthy = unhealthyError(n, t, health.GetError())
				return poll.Permanent{Err: unhealthy}
			}
			return fmt.Errorf("its boot settled and is not healthy: %s", health.GetError())
		case !health.GetHealthy():
			return fmt.Errorf("its boot is not healthy yet: %s", health.GetError())
		case !t.booted(boot):
			// Without a previous boot ID, a reboot into the image that the node already ran is
			// never recognised, because the previous boot may still be answering.
			return errors.New("it reported no boot ID before its reboot, so its boot cannot be told from the boot before")
		}
		if notReady != nil {
			// If a gate's RETRY asks for a look after the ready phase's deadline, look at the
			// deadline instead. The gates then time out there and not at the wait's timeout, so a
			// phase that pauses on a timeout pauses the run.
			if l, later := errors.AsType[poll.Later](notReady); later && readyTimeout > 0 && !readyFrom.IsZero() {
				if left := time.Until(readyFrom.Add(readyTimeout)); l.After > left {
					return readyFailure{poll.Later{After: left, Err: notReady}}
				}
			}
			return readyFailure{notReady}
		}
		return nil
	}
	err := poll.Until(ctx, "", e.timeout(), e.poll(), func(ctx context.Context) error {
		err := look(ctx)
		e.sayState(n.name, err, &state)
		return err
	})
	switch {
	case fellBack != nil:
		return fellBack
	case unhealthy != nil:
		return unhealthy
	case err != nil:
		if rt, ok := errors.AsType[*readyTimedOut](err); ok {
			return rt
		}
		c := compensate(e.failure(ctx, n, atWait))
		if _, ok := errors.AsType[readyFailure](err); ok {
			return e.compensate(ctx, n, c, fmt.Errorf("waiting for %s's ready gate: %w", n.name, err))
		}
		return e.compensate(ctx, n, c, fmt.Errorf("%s: waiting for %s to be found healthy: %w", n.name, t.image, err))
	}
	if n.uncounted {
		// The entry is blessed from the start, so the boot loader does not count its boots. Only
		// the node's own check found this boot healthy.
		e.say("%s: runs %s, found healthy; its boots are not counted", n.name, t.image)
		return nil
	}
	e.say("%s: runs %s, found healthy", n.name, t.image)
	return nil
}

// failed returns the error for a node that fell back from the image it rebooted into, with what its
// boots logged. Upgrades and rollbacks have their own message, see rolledBack. A node that its
// policy held stays held, so that an operator can look at it.
func (e *Engine) failed(n *node, boot *nodev1.BootStatus) error {
	if e.req.Kind == KindUpgrade || e.req.Kind == KindRollback {
		return e.rolledBack(n, boot)
	}
	return fellBackError(n, fmt.Sprintf("%s: its boot of %s failed: it fell back to %s", n.name, statusview.BootImageName(boot.Failed), statusview.BootImageName(boot.Running)), boot)
}

// unhealthyError returns the error for a node whose boot of the target's image settled but was not
// found healthy. why is the reason. The error also says whether the node stays held.
func unhealthyError(n *node, t bootTarget, why string) error {
	return n.stillHeld(fmt.Errorf("%s: its boot of %s settled and is not healthy: %s", n.name, t.image, why))
}

// fellBackError returns an error with msg for a node whose boot failed. It adds whether the node
// stays held and what its boots logged.
func fellBackError(n *node, msg string, boot *nodev1.BootStatus) error {
	if n.held && n.member() {
		msg += "; " + n.heldNote()
	}
	if len(boot.Journal) > 0 {
		msg += "; its boots logged:\n  " + strings.Join(boot.Journal, "\n  ")
	}
	return errors.New(msg)
}

// unreachable is the error of a look that could not reach the node.
type unreachable struct{ err error }

func (u unreachable) Error() string { return u.err.Error() }
func (u unreachable) Unwrap() error { return u.err }

// sayState prints a line about a wait for the node called name if the state that a look found, err,
// differs from the last printed one in state. It then updates state. All looks that could not reach
// the node count as the same state, whatever the error. A look that ends the wait prints nothing,
// because its error explains the reason.
func (e *Engine) sayState(name string, err error, state *string) {
	if _, ok := errors.AsType[poll.Permanent](err); err == nil || ok {
		return
	}
	line := strings.TrimPrefix(err.Error(), name+": ")
	now := line
	if u, ok := errors.AsType[unreachable](err); ok {
		now = "unreachable"
		line = "unreachable: " + flavor.Unnamed(name, u.err).Error()
	}
	if now == *state {
		return
	}
	*state = now
	e.say("%s: %s", name, line)
}
