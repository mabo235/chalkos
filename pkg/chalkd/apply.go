package chalkd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/strs"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/systemctl"
)

// applyRequest is an ApplyConfig request after its config was translated. It has the node's new
// identity, which is empty to keep the current one. It also has the new config set, already checked
// against the running image's schemas, and the original request.
type applyRequest struct {
	identity string
	next     slot.Stored
	msg      *nodev1.ApplyConfigRequest
	// try is how long the config is on trial. Zero applies it permanently.
	try time.Duration
	// trialRollback is set when a trial is rolled back to the config from before it. The image's
	// rules that compare old and new config are skipped, because that config passed them when it
	// was delivered. The rollback of a trial at boot skips them too.
	trialRollback bool
}

func (s *Server) ApplyConfig(ctx context.Context, req *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.muBy.hold("a config delivery")()
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, err
	}
	if req.IgnoreReadiness && (req.Config == "" || req.Staged || req.DiscardPending ||
		req.Materials != nil || req.Trust != nil || len(req.NodeCertificate) != 0 || len(req.NodeKey) != 0) {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "ignore_readiness requires a config-only delivery to the running image")
	}
	// A config on trial is confirmed or rolled back before the node takes another delivery.
	if err := s.refuseOnTrial("another delivery", false); err != nil {
		return nil, err
	}
	try, err := trialOf(req)
	if err != nil {
		return nil, err
	}
	// Upgrades write slots and the pending config. An upgrade, image rollback or trial deadline
	// takes s.mu while it holds s.upgrading, so TryLock refuses this request where Lock would
	// deadlock.
	if req.Config != "" || req.DiscardPending {
		if !s.upgrading.TryLock() {
			return nil, rpc.Errorf(connect.CodeAborted, "an upgrade, an image rollback or the rollback at a trial's deadline is running; apply the config once it ended")
		}
		defer s.upgrading.Unlock()
		defer s.upgradingBy.hold("a config delivery")()
	}
	if req.DiscardPending {
		return s.discardPending(req)
	}
	if req.Staged {
		return s.applyStaged(ctx, req)
	}
	r := applyRequest{msg: req, try: try}
	if req.Config != "" {
		name, err := s.name()
		if err != nil {
			return nil, err
		}
		t, schemas, err := s.runningTarget()
		if err != nil {
			return nil, err
		}
		c, err := configure(name, req.Config, schemas, t)
		if err != nil {
			return nil, err
		}
		r.identity, r.next = string(c.Identity), c
	}
	if req.DryRun {
		return s.dryRun(ctx, r)
	}
	if try > 0 {
		return s.applyTrial(ctx, r)
	}
	return s.apply(ctx, r)
}

// dryRun makes the same checks as apply, and those of a trial when try is set. It answers with what
// the delivery would do, including the write to the staged image's slot or the pending config. The
// caller holds s.mu and, for a request with config, s.upgrading.
func (s *Server) dryRun(ctx context.Context, r applyRequest) (*nodev1.ApplyConfigResponse, error) {
	d, err := s.planDelivery(ctx, r)
	if err != nil {
		return nil, err
	}
	defer d.staged.Discard()
	second, err := s.planSecond(ctx, d)
	if err != nil {
		return nil, err
	}
	o, warnings, err := s.outcome(ctx, d.fx, d.staged.States(), d.msg.FallbackSecret)
	if err != nil {
		return nil, err
	}
	p, err := check.PlanOf(d.fx.checkEffects(), o)
	if err != nil {
		return nil, err
	}
	if r.msg.IgnoreReadiness {
		warnings = append(warnings, "failed runtime readiness checks would be ignored: their effects would continue")
	}
	plan := &nodev1.Plan{Outputs: p.Outputs}
	if !d.keep {
		plan.Version, plan.Replaces = d.stored.Version, d.replaced
	}
	for _, e := range p.Effects {
		plan.Effects = append(plan.Effects, &nodev1.PlannedEffect{Name: e.Name, FiredBy: e.FiredBy, Actions: e.Actions,
			Batch: uint32(e.Batch), After: e.After, SharedWith: e.SharedWith, Readiness: e.Readiness,
			TimeoutSeconds: uint32(e.TimeoutSeconds), Executable: e.Executable})
	}
	for _, u := range p.Units {
		plan.Units = append(plan.Units, &nodev1.PlannedUnit{Name: u.Name, ActiveAction: u.ActiveAction, StartIfInactive: u.StartIfInactive, Effects: u.Effects})
	}
	resp := &nodev1.ApplyConfigResponse{Plan: plan, Warnings: append(d.warnings, warnings...)}
	resp.Changes = append(resp.Changes, storageChanges(d.machine.changes)...)
	if r.try > 0 {
		if err := checkSecondTrial(second); err != nil {
			return nil, err
		}
	}
	second.plan(resp)
	return resp, nil
}

// apply delivers a translated ApplyConfig request to the running image, then to the staged image's
// slot or the pending config. planSecond plans that second write before anything changes. The
// caller holds s.mu and, for a request with config, s.upgrading.
func (s *Server) apply(ctx context.Context, r applyRequest) (*nodev1.ApplyConfigResponse, error) {
	d, err := s.planDelivery(ctx, r)
	if err != nil {
		return nil, err
	}
	defer d.staged.Discard()
	second, err := s.planSecond(ctx, d)
	if err != nil {
		s.refused(d.fx)
		return nil, err
	}
	d.resumeEffects = true
	resp, _, err := d.commitWith(ctx, second)
	return resp, err
}

// delivery is an ApplyConfig request that passed the checks made before the node changes. Replacing
// the trust makes checks of its own, at the start of commit.
type delivery struct {
	s   *Server
	msg *nodev1.ApplyConfigRequest
	// keep is set for a request without config: the node keeps its identity and documents.
	keep bool
	// dir is the running image's config slot, and stored is the config written to it. Both are
	// unset with keep.
	dir    string
	stored slot.Stored
	// replaced is the version of the config that was in the slot before. It is unset with keep.
	replaced string
	// identity is the node's identity after the delivery.
	identity delivered
	// clusterCA has the cluster CAs the node trusts after the delivery.
	clusterCA string
	// materials writes the delivered materials to STATE. It is nil when there are none.
	materials func(stateDir string) error
	// warnings are the warnings of the image's delivery check.
	warnings []string
	// held is set when the slot already has the config, as at the end of a trial's rollback. The
	// delivery applies the config and takes its effects, but does not write the slot again.
	held bool
	// resumeEffects allows a plain ApplyConfig to reuse a failed attempt's checkpoints.
	// Trial and rollback deliveries always run their effects.
	resumeEffects bool
	// written is set once the running slot has the delivered config, whether written now or already
	// there.
	written bool
	// until is a trial's deadline, if set. The delivery must end by then once it has written the
	// slot.
	until time.Time
	// machine is what the config adds to the machine's storage; empty with keep.
	machine machineChange
	fx      *pendingEffects
	staged  *outputs.Staged
}

// planDelivery checks an ApplyConfig request against the node before anything changes, so a
// refused request changes nothing. The caller discards the staged outputs of the delivery.
func (s *Server) planDelivery(ctx context.Context, r applyRequest) (*delivery, error) {
	m := r.msg
	// Without config, the materials are checked against the node's current config.
	d := &delivery{s: s, msg: m, keep: r.identity == ""}
	if d.keep && m.Materials == nil && len(m.NodeCertificate) == 0 && m.Trust == nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request delivers no config, materials, node certificate or trust")
	}
	// A node certificate is checked against the trust the node has when the certificate arrives.
	if m.Trust != nil && len(m.NodeCertificate) > 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "deliver the trust bundle and a node certificate one after the other")
	}
	var err error
	if d.clusterCA, err = s.trustFor(ctx, m.Trust); err != nil {
		return nil, err
	}
	dir, prev, found, err := s.runningSlot()
	if err != nil {
		return nil, err
	}
	data := r.identity
	if d.keep {
		if !found {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "STATE holds no config for the running image, so the node has no identity to keep; deliver config with chalkctl config apply")
		}
		data = string(prev.Identity)
	} else {
		d.dir, d.stored, d.replaced = dir, r.next, prev.Version
	}
	if d.identity, err = s.parseIdentity(data); err != nil {
		return nil, err
	}
	// The rules, effects and renderers get the node's name from its node certificate.
	name, err := s.name()
	if err != nil {
		return nil, err
	}
	// The materials are checked against the running image's declarations. The flavors then check
	// them, together with what the config provides, before the rules run.
	if d.materials, err = planMaterials(m.Materials, s.Loader.Contract.Secrets, materialsDir(s.Paths.StateDir)); err != nil {
		return nil, err
	}
	if err := s.checkMaterialsTrust(m.Materials, m.Trust); err != nil {
		return nil, err
	}
	// The image's delivery check runs before the rules.
	check := hook.Delivery{Phase: hook.PhaseApply, DryRun: m.DryRun, Materials: deliveryMaterials(m.Materials),
		Trust: hook.DeliveryTrust{Cluster: s.cluster(m.Trust), Replaced: m.Trust != nil, ClusterCA: d.clusterCA}, NodeCertificate: len(m.NodeCertificate) > 0}
	if found {
		check.Running = deliveryConfig(prev.Version, prev.Documents)
	}
	if !d.keep {
		check.Config = deliveryConfig(r.next.Version, r.next.Documents)
	}
	if d.warnings, err = s.checkDelivery(ctx, s.runningHooks(), name, check); err != nil {
		return nil, err
	}
	// These are the old and new documents that rules, validators, effects and outputs read. A
	// delivery without config keeps the running slot's documents.
	old := config.Redact(prev.Documents)
	next := old
	if !d.keep {
		next = config.Redact(r.next.Documents)
	}
	// The running image checks the delivery in stages, with the checks of the machine in between.
	// Its rules and validators run here, and its renderers last.
	img, err := s.runningImage()
	if err != nil {
		return nil, err
	}
	if !d.keep {
		// The rules compare the config with the running slot's and with the storage recorded on
		// STATE. They also read the node's facts. A missing or mistyped fallback secret is refused
		// here, before the node trusts the delivered cluster CAs.
		f := s.factsFor(ctx, next, old, m.FallbackSecret)
		in := rules.Input{Documents: next, Old: old, Node: name, Facts: f}
		if r.trialRollback {
			in.Old = config.Redacted{}
		}
		if err := img.Rules(in); err != nil {
			return nil, s.elsewhere(err, d.identity.section, nil)
		}
		// A delivery without config changes no document, so it skips the image's validators.
		if err := img.Validate(ctx, name, next); err != nil {
			return nil, err
		}
	}
	if err := s.checkNodeCertificate(m.NodeCertificate, m.NodeKey); err != nil {
		return nil, err
	}
	if !d.keep {
		if d.machine, err = s.machineChanges(d.identity.section); err != nil {
			return nil, err
		}
	}
	// A config can only go on trial if a rollback can undo all of it.
	if r.try > 0 {
		if err := checkTrial(found, d.replaced, r.next.Version, d.machine); err != nil {
			return nil, err
		}
	}
	// The effects depend on what changes in the documents, the facts and the rendered outputs. Old
	// and new documents are both read with the running image's schemas, because the slot belongs to
	// that image.
	if d.fx, err = s.effectsOf(ctx, name, next, old, img.Schemas, m.FallbackSecret, m.DryRun); err != nil {
		return nil, err
	}
	// Every output is rendered from the delivered documents and checked. If a service would reject
	// one, the whole delivery is refused. A delivery without config changes no document, so a
	// failing output does not refuse it.
	if d.staged, err = s.renderOutputs(ctx, img, name, next, !d.keep, m.DryRun); err != nil {
		s.refused(d.fx)
		return nil, err
	}
	return d, nil
}

// commit applies a planned delivery. The changes come in this order:
//  1. the cluster CAs, which the flavor checked against what it keeps;
//  2. the machine's storage, the identity and what the flavor derives from the config;
//  3. the node certificate, the materials and what the flavor keeps of them;
//  4. the running slot, which keeps the replaced config as the image's previous one;
//  5. the effects.
//
// Until the slot is written, STATE has the old identity and documents, and a boot applies those
// completely. A retry applies the identity and the granted units' config again.
//
// The baseline records what the delivery applies before its first change. A retry or any later
// delivery can then take the effects of what a failed or interrupted attempt changed.
//
// storage.json belongs to the machine and not to an image. applyStorage records the section after
// it has made the additive changes, so a retry does not repeat them.
//
// If commit fails, started reports whether the node may have changed. It is false when commit was
// refused while recording the attempt or checking the new trust. Such a commit changed nothing and
// records no activation.
func (d *delivery) commit(ctx context.Context) (_ *nodev1.ApplyConfigResponse, started bool, err error) {
	s, m := d.s, d.msg
	if err := s.recordAttempt(d.fx, d.staged.States()); err != nil {
		s.refused(d.fx)
		return nil, false, err
	}
	if m.Trust != nil {
		if err := s.Certificate.ReplaceTrust(m.Trust, peerOf(ctx)...); err != nil {
			if isRefusedTrust(err) {
				s.refused(d.fx)
				return nil, false, err
			}
			return nil, true, err
		}
		log.Printf("trusting %s and %s of cluster %s from now on", strs.Count(strings.Count(d.clusterCA, "-----BEGIN CERTIFICATE-----"), "cluster CA"),
			strs.Count(len(s.Certificate.NodeIssuers()), "node issuer"), s.Certificate.Cluster())
		s.closeRefused()
	}
	resp, err := d.apply(ctx)
	return resp, true, err
}

// commitWith commits d and then makes the write that planSecond planned for it. The second write
// happens as soon as the running slot has d's config, even if an effect failed. The config counts
// as applied then, so the next image or the pending config must get it too. If the commit failed,
// the error also includes the second write's error or warnings, because there is no response to
// carry them.
func (d *delivery) commitWith(ctx context.Context, second secondWrite) (_ *nodev1.ApplyConfigResponse, started bool, err error) {
	resp, started, err := d.commit(ctx)
	if !d.written {
		return resp, started, err
	}
	if err != nil {
		lost := &nodev1.ApplyConfigResponse{}
		// The rollback fails anyway, so a failed second write is an error with all it did.
		second.rollback = false
		if werr := second.write(ctx, d.s, d.stored.Version, d.msg.FallbackSecret, lost); werr != nil {
			err = fmt.Errorf("%w; %w", err, werr)
		} else if len(lost.Warnings) > 0 {
			err = fmt.Errorf("%w; %s", err, strings.Join(lost.Warnings, "; "))
		}
		return nil, started, err
	}
	if err := second.write(ctx, d.s, d.stored.Version, d.msg.FallbackSecret, resp); err != nil {
		return nil, started, err
	}
	return resp, started, nil
}

// apply makes the changes of a commit that follow the cluster CAs. It records their progress as the
// config's activation.
func (d *delivery) apply(ctx context.Context) (_ *nodev1.ApplyConfigResponse, err error) {
	s, m := d.s, d.msg
	// granted are the units whose granted materials the delivery changed.
	var granted []string
	activation := d.beginActivation()
	defer func() { activation.finish(err) }()
	if !d.keep {
		activation.step("apply machine storage")
		if err := s.applyMachine(ctx, d.machine, m.FallbackSecret); err != nil {
			return nil, err
		}
		// Without new materials, grant the ones the node already has. An earlier delivery may have
		// stored materials but failed to grant them. Applying the identity would grant them too,
		// but would not restart the units.
		if d.materials == nil {
			activation.step("grant materials")
			var err error
			if granted, err = s.Loader.GrantMaterials(); err != nil {
				return nil, rpc.Errorf(connect.CodeInternal, "%w", err)
			}
		}
		// The effects later make networkd and chrony read the identity's units and time servers
		// again.
		activation.step("apply node identity")
		if err := s.Loader.Apply(d.identity.data); err != nil {
			return nil, fmt.Errorf("apply the identity: %w", err)
		}
	}
	if len(m.NodeCertificate) > 0 {
		activation.step("replace node certificate")
		if err := s.Certificate.Replace(string(m.NodeCertificate), string(m.NodeKey), time.Now()); err != nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
		}
		log.Printf("serving a delivered node certificate; it expires %s", s.Certificate.Current().Leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if d.materials != nil {
		activation.step("keep materials")
		if err := d.materials(s.Paths.StateDir); err != nil {
			return nil, rpc.Errorf(connect.CodeInternal, "%w", err)
		}
		var err error
		if granted, err = s.Loader.GrantMaterials(); err != nil {
			return nil, rpc.Errorf(connect.CodeInternal, "%w", err)
		}
	}
	// From here on, the delivery continues even if the client disconnects.
	ctx, cancel := deliveryContext(ctx, s.lifetime(), d.until)
	defer cancel()
	// One rename writes both the documents and the identity.
	if !d.keep && !d.held {
		activation.step("store config")
		d.stored.Identity = d.identity.data
		if err := slot.WriteKeepingPrevious(d.dir, d.stored); err != nil {
			// If the write failed after it replaced the slot, the slot has the new config. The
			// second write must then still happen.
			_, d.written = errors.AsType[*slot.ReplacedError](err)
			return nil, fmt.Errorf("store the config: %w", err)
		}
	}
	d.written = !d.keep
	// If the delivery had materials or granted new files, restart the granted units that still run
	// with old files.
	grantedChanged := d.materials != nil || len(granted) > 0
	restarted, warnings, err := s.consume(ctx, d.fx, d.staged, activation, !d.keep, m.FallbackSecret, m.IgnoreReadiness)
	if err != nil {
		// The units' files are already written, so restart the units even though the effects
		// failed. They may have failed because ctx ended, so the restart gets its own time.
		if grantedChanged && s.lifetime().Err() == nil {
			restartCtx, cancel := deliveryContext(context.WithoutCancel(ctx), s.lifetime(), time.Now().Add(grantedRestartTimeout))
			defer cancel()
			if w := s.restartGranted(restartCtx, granted, nil); w != "" {
				err = fmt.Errorf("%w; %s", err, w)
			}
		}
		return nil, err
	}
	if grantedChanged {
		if w := s.restartGranted(ctx, granted, restarted); w != "" {
			warnings = append(warnings, w)
		}
	}
	// A delivery without config, such as a rotation's, forces no renewal. The renewal would restart
	// services on top of the restarts the rotation waits for. Force the renewal only now, because
	// restarting the loops earlier would have ended it.
	if s.RenewOnApplyConfig && !d.keep && s.Renewal != nil && s.Renewal.Renew != nil {
		log.Print("renewing the node certificate, as this test image does after each config")
		s.Renewal.Force()
	}
	resp := &nodev1.ApplyConfigResponse{RestartedUnits: restarted, Warnings: append(d.warnings, warnings...)}
	resp.Changes = append(resp.Changes, storageChanges(d.machine.changes)...)
	return resp, nil
}

// restartGranted restarts the units whose granted files the delivery changed, because a unit reads
// its credentials only when it starts. It also restarts the pending units: an earlier delivery's
// restart left them on old files, and a retry finds those files unchanged. Units in restarted are
// skipped, as the effects already restarted them.
//
// Units are restarted with try-restart, so a unit that has stopped stays stopped. A pending unit
// that failed was running before, so it gets a full restart. A failed restart is only a warning:
// the materials are delivered, and Status reports the unit as pending.
func (s *Server) restartGranted(ctx context.Context, changed, restarted []string) string {
	pending, err := s.pendingUnits(ctx)
	if err != nil {
		log.Printf("read which granted units run with their files: %v; restarting those whose files changed", err)
	}
	var tryRestart, restart []string
	for _, unit := range changed {
		if !slices.Contains(restarted, unit) && !slices.ContainsFunc(pending, func(u systemctl.UnitStart) bool { return u.Unit == unit }) {
			tryRestart = append(tryRestart, unit)
		}
	}
	for _, u := range pending {
		switch {
		case slices.Contains(restarted, u.Unit):
		case u.ActiveState == "failed":
			restart = append(restart, u.Unit)
		default:
			tryRestart = append(tryRestart, u.Unit)
		}
	}
	slices.Sort(tryRestart)
	var warnings []string
	for _, run := range []struct {
		verb  string
		units []string
	}{{"try-restart", tryRestart}, {"restart", restart}} {
		verb, units := run.verb, run.units
		if len(units) == 0 {
			continue
		}
		if _, err := tool.Run(ctx, s.Run, "systemctl", append([]string{verb}, units...)...); err != nil {
			warning := fmt.Sprintf("restart the units that do not run with their granted materials, %s: %v", strings.Join(units, ", "), err)
			log.Print(warning)
			warnings = append(warnings, warning)
			continue
		}
		log.Printf("%sed %s, which did not run with their granted materials", verb, strings.Join(units, ", "))
	}
	return strings.Join(warnings, "; ")
}
