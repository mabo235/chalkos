package chalkd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// trialFile is the path of the trial record in STATE, relative to its mount point.
const trialFile = "chalkd/trial"

// trialStagedSlot is the path of a trial's copy of the staged image's config slot, relative to
// STATE's mount point. The copy is made when the trial's config is delivered, after the staged
// image's checker passed it. A confirmation writes it to the real slot. It is removed with the
// trial's record.
const trialStagedSlot = "chalkd/trial-staged"

// trialRecord is a config on trial. Only the running slot is written when the config is delivered.
// Everything else waits for the confirmation, so a rollback does not have to undo it.
type trialRecord struct {
	// Slot is the name of the config's slot in the slots directory. Previous is the version the
	// slot ran before. The slot keeps it as its previous config, and a rollback delivers it again.
	Slot     string    `json:"slot"`
	Version  string    `json:"version"`
	Previous string    `json:"previous"`
	Deadline time.Time `json:"deadline"`
	// IgnoreUnits are left out of the trial's health check, in addition to those the image ignores.
	IgnoreUnits []string `json:"ignoreUnits,omitempty"`
	// Error is why the last attempt to roll back or finish the trial failed, or why the slot could
	// not be read at the deadline. Attempts counts the failures. Changed is set once a failed
	// attempt has changed the node. A retry or a rollback on request then has to finish it.
	Error    string `json:"error,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	Changed  bool   `json:"changed,omitempty"`
	// Staged is the hex root hash of the staged image, if a confirmation has to write its slot from
	// the copy at trialStagedSlot. Pending is set if a confirmation has to replace the pending
	// config.
	Staged  string `json:"staged,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

// readTrial reads the trial record in stateDir. open is false if there is none.
func readTrial(stateDir string) (r trialRecord, open bool, err error) {
	data, err := os.ReadFile(filepath.Join(stateDir, trialFile))
	if errors.Is(err, fs.ErrNotExist) {
		return trialRecord{}, false, nil
	}
	if err != nil {
		return trialRecord{}, false, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return trialRecord{}, false, fmt.Errorf("parse the trial record: %w", err)
	}
	if h, err := hex.DecodeString(r.Slot); err != nil || len(h) == 0 || r.Version == "" || r.Previous == "" {
		return trialRecord{}, false, errors.New("the trial record names no slot and versions")
	}
	if r.Deadline.IsZero() {
		return trialRecord{}, false, errors.New("the trial record names no deadline")
	}
	return r, true, nil
}

// sameTrial reports whether r and o are the same trial, with the same deadline and ignored units,
// and no failed rollback was recorded between them.
func (r trialRecord) sameTrial(o trialRecord) bool {
	return r.Slot == o.Slot && r.Version == o.Version && r.Previous == o.Previous && r.Deadline.Equal(o.Deadline) && slices.Equal(r.IgnoreUnits, o.IgnoreUnits) &&
		r.Error == o.Error && r.Attempts == o.Attempts && r.Changed == o.Changed && r.Staged == o.Staged && r.Pending == o.Pending
}

// writeTrial writes the trial record in stateDir and syncs it, so that it survives a crash after
// writeTrial returns.
func writeTrial(stateDir string, r trialRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(stateDir, trialFile), append(data, '\n'), 0o644)
}

// removeTrialRecord removes the trial record and syncs its directory. Without the sync, a boot
// after a power cut could roll back a config whose trial had ended.
func removeTrialRecord(stateDir string) error {
	path := filepath.Join(stateDir, trialFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(path))
}

// removeStagedCopy removes the copy of the staged image's slot at trialStagedSlot after the trial's
// record is gone. It logs a failure. A copy without a record is harmless. A confirmation only
// writes it to a slot while a record refers to it, and a new trial writes its own copy before its
// record. The boot and chalkd's start remove a leftover copy.
func removeStagedCopy(stateDir string) {
	if err := slot.Remove(filepath.Join(stateDir, trialStagedSlot)); err != nil {
		log.Printf("remove the copy of the staged image's config slot the trial kept: %v", err)
	}
}

// trialState is the state of a trial, read from its slot.
type trialState int

const (
	// trialApplied: the slot runs the config on trial. Its previous config is the one from before
	// the trial, which a rollback delivers again.
	trialApplied trialState = iota
	// trialEnded: the slot runs the config from before the trial. Either the trial was rolled back,
	// or it was never applied, for example after a crash before the slot was written.
	trialEnded
	// trialLost: the slot runs neither config, or its previous config is not the one from before
	// the trial.
	trialLost
)

// state returns the trial's slot in slots and the trial's state. An interrupted write can leave the
// previous link pointing at the config the slot runs, which does not count as a previous config.
func (r trialRecord) state(slots string) (string, trialState, error) {
	dir := filepath.Join(slots, r.Slot)
	running, err := slot.Version(dir)
	if err != nil {
		return dir, trialLost, err
	}
	previous, err := slot.Version(slot.Previous(dir))
	if err != nil {
		return dir, trialLost, err
	}
	switch {
	case running == r.Previous:
		return dir, trialEnded, nil
	case running == r.Version && previous == r.Previous:
		return dir, trialApplied, nil
	}
	return dir, trialLost, nil
}

// ConfirmConfig ends a trial if the node is healthy, and the node keeps the config. The health
// check includes the flavor's checks, which can be slow. It runs before s.mu is taken, so it does
// not delay a delivery or the deadline. If the trial's record changes in the meantime, for example
// by a failed rollback at the deadline, the request is refused with UNAVAILABLE and the client can
// try again. After its deadline, a trial can only be confirmed if its rollback failed without
// changing the node.
func (s *Server) ConfirmConfig(ctx context.Context, req *nodev1.ConfirmConfigRequest) (*nodev1.ConfirmConfigResponse, error) {
	version := req.Version
	if version == "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request names no config version to confirm")
	}
	// An unreadable record, or a trial that cannot be confirmed, is reported below, under the lock.
	checked, open, err := readTrial(s.Paths.StateDir)
	if err == nil && open && checked.Version == version && checked.confirmable(time.Now()) && s.Healthy != nil {
		if err := s.Healthy(ctx, checked.IgnoreUnits); err != nil {
			return nil, rpc.Errorf(connect.CodeUnavailable, "the node is not healthy: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.muBy.hold("a config's confirmation")()
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, err
	}
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		return nil, s.unreadableTrial(err)
	}
	if !open {
		_, running, err := s.runningVersion()
		if err != nil {
			return nil, err
		}
		// The client may repeat a confirmation because the first response was lost. The node then
		// already runs the config. If the first attempt crashed after it removed the record, the
		// copy of the staged slot was never written, and unwrittenCopy warns about it.
		if running == version {
			return &nodev1.ConfirmConfigResponse{Warnings: s.unwrittenCopy(version)}, nil
		}
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "no trial is open, and the node runs config %s, not %s", running, version)
	}
	if r.Version != version {
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the trial is of config %s, not %s", r.Version, version)
	}
	if !r.sameTrial(checked) {
		return nil, rpc.Errorf(connect.CodeUnavailable, "the trial changed while the node's health was checked")
	}
	_, st, serr := r.state(s.Loader.Slots)
	if d := decideTrial(trialConfirming, r, st, serr, time.Now()); d.action == trialRefuse {
		return nil, s.refuseConfirmation(r, d)
	}
	// Remove the record first. The staged slot and the pending config may only be written once no
	// boot, deadline or rollback can undo the trial. After a crash or a failed write here they stay
	// as they were, and delivering the config again writes them.
	if err := s.closeTrial(); err != nil {
		return nil, fmt.Errorf("end the trial: %w", err)
	}
	log.Printf("config %s was confirmed; its trial ended", version)
	warnings := s.writeHeldBack(r)
	removeStagedCopy(s.Paths.StateDir)
	return &nodev1.ConfirmConfigResponse{Warnings: warnings}, nil
}

// refuseConfirmation returns the error for a refused confirmation of the trial r. d has the reason.
func (s *Server) refuseConfirmation(r trialRecord, d trialDecision) error {
	switch d.refusal {
	case refusePastDeadline:
		return rpc.Errorf(connect.CodeFailedPrecondition, "the trial of config %s ended at its deadline, %s", r.Version, r.Deadline.UTC().Format(time.RFC3339))
	case refuseRollbackChanged:
		return rpc.Errorf(connect.CodeFailedPrecondition, "a rollback of config %s failed after it changed the node: %s; chalkd tries again each minute, or chalkctl config rollback %s finishes it now", r.Version, r.Error, s.nodeName())
	case refuseSlotUnreadable:
		return fmt.Errorf("read the trial's config slot: %w", d.err)
	}
	return rpc.Errorf(connect.CodeFailedPrecondition, "the node does not run config %s on trial with config %s as its previous config", r.Version, r.Previous)
}

// writeHeldBack writes what the delivery of the confirmed trial r held back. That is either the
// staged image's slot, from the copy its checker passed, or the pending config. Neither can have
// changed during the trial, because deliveries, upgrades, activations and image rollbacks are
// refused.
//
// If a write fails, the slot or pending config stays as it was and a warning is returned.
// Delivering the config again writes it. The caller holds s.mu.
func (s *Server) writeHeldBack(r trialRecord) []string {
	switch {
	case r.Staged != "":
		switch err := s.writeStagedCopy(r.Staged); {
		case errors.Is(err, errStagedRuns):
			return []string{fmt.Sprintf("config %s is confirmed, but the image %.12s, staged in the inactive slot when the trial began, is the running image now, and its config slot never got the config; deliver the config again to write it", r.Version, r.Staged)}
		case errors.Is(err, errNoLongerStaged):
			return []string{fmt.Sprintf("config %s is confirmed, but the image %.12s is no longer staged in the inactive slot, so the config it checked for its slot is dropped", r.Version, r.Staged)}
		case errors.Is(err, errKnownGood):
			return []string{fmt.Sprintf("config %s is confirmed, but the image %.12s staged in the inactive slot is the one the node falls back to now while the boot it runs is not found healthy, so its config stays as it last ran and the config it checked for its slot is dropped", r.Version, r.Staged)}
		case err != nil:
			return []string{fmt.Sprintf("config %s is confirmed, but writing the config slot of the image %.12s staged in the inactive slot failed, so it keeps its earlier config: %v; deliver the config again to write it", r.Version, r.Staged, err)}
		}
	case r.Pending:
		running, _, err := slot.Read(filepath.Join(s.Loader.Slots, r.Slot))
		if err == nil {
			_, err = s.storePending(running)
		}
		if err != nil {
			return []string{fmt.Sprintf("config %s is confirmed, but replacing the pending config with it failed, so the pending config stays: %v; deliver the config again to replace it", r.Version, err)}
		}
	}
	return nil
}

// unwrittenCopy returns a warning if an earlier confirmation of version removed the record but
// crashed before writeHeldBack. In that case the trial's copy has version, while the image that is
// still staged has another config. A known-good image gets no warning. Neither does a pending
// config that was not replaced, because the next upgrade checks it. The caller holds s.mu.
func (s *Server) unwrittenCopy(version string) []string {
	held, found, err := slot.Read(filepath.Join(s.Paths.StateDir, trialStagedSlot))
	if err != nil {
		log.Printf("read the copy of the staged image's config slot a trial kept: %v", err)
		return nil
	}
	if !found || held.Version != version {
		return nil
	}
	sl, ok, err := s.stagedEntry()
	if err != nil {
		log.Printf("find the staged image: %v", err)
		return nil
	}
	if !ok || sl.knownGood() {
		return nil
	}
	image := sl.entry.RootHash
	current, err := slot.Version(slot.Dir(s.Loader.Slots, image))
	if err != nil {
		log.Printf("read the staged image's config slot: %v", err)
		return nil
	}
	if current == version {
		return nil
	}
	return []string{fmt.Sprintf("config %s is confirmed, but the confirmation that ended its trial stopped before it wrote the config slot of the image %x staged in the inactive slot, which keeps config %s; deliver the config again to write it", version, image[:6], cmp.Or(current, "none"))}
}

// The reasons why writeStagedCopy does not write the copy. The image is no longer staged in the
// inactive slot, it is now the running image, or it is now the node's known-good image.
var (
	errNoLongerStaged = errors.New("the image is no longer staged")
	errStagedRuns     = errors.New("the staged image is the running one")
	errKnownGood      = errors.New("the staged image is the known-good one")
)

// writeStagedCopy writes the trial's copy at trialStagedSlot to the slot of the staged image.
// staged is the image's hex root hash. The image must still be staged with a slot in STATE, and
// must not be the running or the known-good image. A known-good image keeps the config it last ran.
// Otherwise the copy is not written, and the error says why.
//
// No other image can be staged during a trial. But if the rollback of the trial fails at boot, the
// staged image may be running while the record is still open. A boot that is not found healthy can
// also make the staged image the known-good one. The caller holds s.mu.
func (s *Server) writeStagedCopy(staged string) error {
	image, err := hex.DecodeString(staged)
	if err != nil {
		return fmt.Errorf("the trial's record names no image: %w", err)
	}
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		return err
	}
	if bytes.Equal(image, running) {
		log.Printf("the image %.12s runs now, so the copy of its config slot the trial kept is dropped", staged)
		return errStagedRuns
	}
	sl, ok, err := s.stagedEntry()
	if err != nil {
		return fmt.Errorf("find the staged image: %w", err)
	}
	if !ok || !bytes.Equal(sl.entry.RootHash, image) || !s.keepsSlot(image) {
		log.Printf("the image %.12s is no longer staged, so the copy of its config slot the trial kept is dropped", staged)
		return errNoLongerStaged
	}
	if sl.knownGood() {
		log.Printf("the image %.12s is the node's known-good image now, so the copy of its config slot the trial kept is dropped", staged)
		return errKnownGood
	}
	held, found, err := slot.Read(filepath.Join(s.Paths.StateDir, trialStagedSlot))
	switch {
	case err != nil:
		return err
	case !found:
		return errors.New("the trial's copy of the slot is gone")
	}
	if err := slot.Write(slot.Dir(s.Loader.Slots, image), held); err != nil {
		return err
	}
	log.Printf("the image %.12s staged in the inactive slot has config %s too", staged, held.Version)
	return nil
}

// endTrial closes the trial and removes its copy of the staged image's slot. The caller holds s.mu.
func (s *Server) endTrial() error {
	if err := s.closeTrial(); err != nil {
		return err
	}
	removeStagedCopy(s.Paths.StateDir)
	return nil
}

// closeTrial removes the trial's record and then stops its deadline. If the record cannot be
// removed, the deadline stays armed so that the trial is not lost. The caller holds s.mu.
func (s *Server) closeTrial() error {
	if err := removeTrialRecord(s.Paths.StateDir); err != nil {
		return err
	}
	s.trial.stop()
	return nil
}

// dropLostTrial ends the trial r when its slot runs neither the config on trial nor the one from
// before it. There is nothing left to confirm or roll back. The caller holds s.mu.
func (s *Server) dropLostTrial(r trialRecord) error {
	log.Printf("the trial of config %s ended: its slot runs neither it nor config %s", r.Version, r.Previous)
	return s.endTrial()
}

// trialStatus returns the config on trial for Status, or nil if there is none. If the record cannot
// be read, it logs the error and returns it as the string.
func (s *Server) trialStatus() (*nodev1.ConfigTrial, string) {
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		log.Printf("read the record of the config's trial: %v", err)
		return nil, err.Error()
	}
	if !open {
		return nil, ""
	}
	return &nodev1.ConfigTrial{Version: r.Version, PreviousVersion: r.Previous, Deadline: timestamppb.New(r.Deadline), Error: r.Error, IgnoreUnits: r.IgnoreUnits, RollbackChanged: r.Changed}, ""
}

// unreadableTrial returns the refusal of a request when err prevented reading the trial's record.
// The record stays until RollbackConfig removes it, because a rollback is always a safe way to end
// a trial. The reason in the error tells clients such as chalkctl that only a rollback helps.
func (s *Server) unreadableTrial(err error) error {
	return rpc.Reasonf(connect.CodeFailedPrecondition, reason.TrialRecordUnreadable, "read the record of the config's trial: %w; other changes are refused until chalkctl config rollback %s restores the previous config, which removes the record", err, s.nodeName())
}

// lockSlots takes s.upgrading for what, a change of the image slots. It refuses with ABORTED if
// s.upgrading is already held. It also refuses during a trial, or if the call's fencing token is
// stale (see rpc.FenceStill). The caller holds s.upgrading until it calls unlock, and takes s.mu
// only while it reads or writes what s.mu guards.
func (s *Server) lockSlots(ctx context.Context, what string) (unlock func(), err error) {
	if !s.upgrading.TryLock() {
		return nil, rpc.Errorf(connect.CodeAborted, "an upgrade, an image rollback, a config delivery or the rollback at a trial's deadline is running")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = rpc.FenceStill(ctx)
	if err == nil {
		err = s.refuseOnTrial(what, true)
	}
	if err != nil {
		s.upgrading.Unlock()
		return nil, err
	}
	release := s.upgradingBy.hold(what)
	return func() {
		release()
		s.upgrading.Unlock()
	}, nil
}

// refuseOnTrial refuses what, a change of the node, while a config is on trial. The trial's
// rollback can then restore what the node ran before.
//
// If the slot already runs the config from before the trial, the trial is finished first and the
// change goes ahead. A failed rollback, or a crash that left the record, can cause this. Finishing
// needs s.upgrading. holdsUpgrading says that the caller holds it. Otherwise refuseOnTrial tries to
// take it, and refuses with ABORTED if it is held.
//
// If the slot runs neither config, the record is removed and the change goes ahead. The caller
// holds s.mu, which a trial's delivery also holds while it writes the record.
func (s *Server) refuseOnTrial(what string, holdsUpgrading bool) error {
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		return s.unreadableTrial(err)
	}
	if !open {
		return nil
	}
	_, st, serr := r.state(s.Loader.Slots)
	switch d := decideTrial(trialChanging, r, st, serr, time.Now()); d.action {
	case trialFinish:
		if !holdsUpgrading {
			if !s.upgrading.TryLock() {
				return rpc.Errorf(connect.CodeAborted, "the trial of config %s ended, and its record goes once the node delivered config %s again, which waits for the upgrade, the image rollback or the rollback at a trial's deadline that runs; try again once it ended", r.Version, r.Previous)
			}
			defer s.upgrading.Unlock()
		}
		return s.finishTrial(r)
	case trialDrop:
		if err := s.dropLostTrial(r); err != nil {
			return fmt.Errorf("remove the record of the lost trial of config %s: %w", r.Version, err)
		}
		return nil
	default:
		if d.err != nil {
			log.Printf("read the trial's config slot: %v", d.err)
		}
	}
	name := s.nodeName()
	return rpc.Errorf(connect.CodeFailedPrecondition, "config %s is on trial until %s: confirm it with chalkctl config confirm %s, or roll it back with chalkctl config rollback %s, before %s",
		r.Version, r.Deadline.UTC().Format(time.RFC3339), name, name, what)
}

// maxTrial is the longest allowed trial. The node takes no other change during a trial, so it must
// not last too long.
const maxTrial = 24 * time.Hour

// unitName matches the name of a systemd unit, which ends in the suffix of a unit type.
var unitName = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]+\.(service|socket|device|mount|automount|swap|target|path|timer|slice|scope)$`)

// trialOf returns how long a request's config is on trial, or zero if it is not. A trial may only
// deliver config, and only to the running image, because a rollback does not undo anything else.
// The units ignored by the health check must be valid unit names, because the check compares them
// with systemctl's output.
func trialOf(m *nodev1.ApplyConfigRequest) (time.Duration, error) {
	if m.Try == nil {
		if len(m.IgnoreUnits) > 0 {
			return 0, rpc.Errorf(connect.CodeInvalidArgument, "ignore_units goes with try")
		}
		return 0, nil
	}
	d := m.Try.AsDuration()
	switch {
	case m.Config == "" || m.Staged:
		return 0, rpc.Errorf(connect.CodeInvalidArgument, "a trial delivers config to the running image")
	case m.Materials != nil || len(m.NodeCertificate) > 0 || m.Trust != nil:
		return 0, rpc.Errorf(connect.CodeInvalidArgument, "a trial delivers config alone: a rollback keeps the cluster CAs, the node certificate and the materials, so deliver them without a trial")
	case !m.Try.IsValid() || d <= 0 || d > maxTrial:
		return 0, rpc.Errorf(connect.CodeInvalidArgument, "a trial lasts more than 0s and at most %v, not %v", maxTrial, d)
	}
	for _, u := range m.IgnoreUnits {
		if len(u) > 255 || !unitName.MatchString(u) {
			return 0, rpc.Errorf(connect.CodeInvalidArgument, "%q is no unit name, such as demo.service", u)
		}
	}
	return d, nil
}

// checkTrial refuses a trial that a rollback could not fully undo. That is the case if the slot has
// no config to roll back to, already runs the config, or if the config changes the machine's
// storage.
func checkTrial(found bool, running, next string, m machineChange) error {
	switch {
	case !found || running == "":
		return rpc.Errorf(connect.CodeFailedPrecondition, "STATE holds no config of the running image to roll back to; deliver the config without a trial")
	case running == next:
		return rpc.Errorf(connect.CodeFailedPrecondition, "the node runs config %s already; a trial needs a config that changes it", next)
	case len(m.changes) > 0:
		c := m.changes[0]
		return rpc.Errorf(connect.CodeFailedPrecondition, "the config changes the node's storage, volume %s: %s, which a rollback cannot undo; deliver it without a trial", c.Volume, c.Reason)
	}
	return nil
}

// applyTrial delivers config on trial. The record is written to STATE and synced before the
// delivery changes anything, so a crash or a boot never finds the config on trial without its
// record. Afterwards settleTrial arms the deadline or ends the trial.
//
// The staged image checks the config first. Its slot and the pending config are only written by a
// confirmation, so a rollback does not have to restore them. The caller holds s.mu and s.upgrading.
func (s *Server) applyTrial(ctx context.Context, r applyRequest) (*nodev1.ApplyConfigResponse, error) {
	d, err := s.planDelivery(ctx, r)
	if err != nil {
		return nil, err
	}
	defer d.staged.Discard()
	rec := trialRecord{Slot: filepath.Base(d.dir), Version: d.stored.Version, Previous: d.replaced, IgnoreUnits: r.msg.IgnoreUnits}
	second, err := s.planSecond(ctx, d)
	if err == nil {
		err = checkSecondTrial(second)
	}
	if err == nil {
		err = s.holdBack(&rec, second)
	}
	if err != nil {
		s.refused(d.fx)
		return nil, err
	}
	// The trial starts here, after the staged image's check. That check mounts the image's store
	// and runs its checker and renderers, which must not use up the trial's time.
	rec.Deadline = time.Now().Add(r.try)
	if err := writeTrial(s.Paths.StateDir, rec); err != nil {
		s.refused(d.fx)
		return nil, fmt.Errorf("record the trial: %w", err)
	}
	d.until = rec.Deadline
	resp, _, err := d.commit(ctx)
	settled, ferr := s.settleTrial(rec, trialDelivered)
	if err == nil {
		log.Printf("config %s is on trial until %s; it rolls back to config %s unless confirmed", rec.Version, rec.Deadline.UTC().Format(time.RFC3339), rec.Previous)
		second.plan(resp)
		return resp, nil
	}
	switch {
	case settled.action == trialArm && settled.err != nil:
		return nil, fmt.Errorf("%w; the trial of config %s stays open until %s, but its slot could not be read: %v", err, rec.Version, rec.Deadline.UTC().Format(time.RFC3339), settled.err)
	case settled.action == trialArm:
		return nil, fmt.Errorf("%w; config %s stays on trial until %s", err, rec.Version, rec.Deadline.UTC().Format(time.RFC3339))
	case settled.action == trialFinish && ferr != nil:
		return nil, fmt.Errorf("%w; %v", err, ferr)
	case settled.action == trialFinish:
		return nil, fmt.Errorf("%w; config %s is delivered again, and no trial is open", err, rec.Previous)
	}
	return nil, err
}

// checkSecondTrial refuses a trial if the staged image's config would change the machine's storage.
// A rollback cannot undo that.
func checkSecondTrial(w secondWrite) error {
	if len(w.slot.machine.changes) > 0 {
		c := w.slot.machine.changes[0]
		return rpc.Errorf(connect.CodeFailedPrecondition, "the config changes the node's storage for the image %x staged in the inactive slot, volume %s: %s, which a rollback cannot undo; deliver it without a trial", w.image[:6], c.Volume, c.Reason)
	}
	return nil
}

// holdBack records in rec which part of w the trial's confirmation has to write. For a staged
// image, it first saves the slot its checker passed to the copy at trialStagedSlot. rec has not
// been written to disk yet. The caller holds s.mu.
func (s *Server) holdBack(rec *trialRecord, w secondWrite) error {
	switch {
	case w.image != nil:
		dir := filepath.Join(s.Paths.StateDir, trialStagedSlot)
		if err := atomicfile.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return fmt.Errorf("keep the staged image's config slot for the trial: %w", err)
		}
		if err := slot.Write(dir, w.slot.next); err != nil {
			return fmt.Errorf("keep the staged image's config slot for the trial: %w", err)
		}
		rec.Staged = hex.EncodeToString(w.image)
	case w.pending != "":
		rec.Pending = true
	}
	return nil
}

// settleTrial settles the trial r after the event ev, which is the end of its delivery or chalkd's
// start. It returns the decision of decideTrial:
//
//   - If the slot runs the config on trial or cannot be read, it arms the deadline.
//   - If the slot runs the config from before the trial, it finishes the trial.
//   - Otherwise it removes the record. If that fails, the deadline tries again.
//
// The caller holds s.mu and s.upgrading.
func (s *Server) settleTrial(r trialRecord, ev trialEvent) (trialDecision, error) {
	_, st, err := r.state(s.Loader.Slots)
	d := decideTrial(ev, r, st, err, time.Now())
	switch d.action {
	case trialArm:
		if d.err != nil {
			log.Printf("read the config of the trial's slot: %v; its deadline decides", d.err)
		}
		s.armTrial(r, d.after)
	case trialFinish:
		return d, s.finishTrial(r)
	case trialDrop:
		if err := s.dropLostTrial(r); err != nil {
			// At the deadline the trial is found lost again, and the record is removed then.
			log.Printf("remove the record of the config's trial: %v; trying again in %v", err, s.trial.retry())
			s.armTrial(r, s.trial.retry())
		}
	}
	return d, nil
}

// trialRollbackTimeout limits a rollback at a trial's deadline, and the delivery that finishes a
// trial. An attempt that takes longer counts as failed and is repeated.
const trialRollbackTimeout = 5 * time.Minute

// trialDeadline rolls back the config on trial at its deadline. s.mu guards it.
type trialDeadline struct {
	// timer fires at the deadline. It is nil without a trial.
	timer *time.Timer
	// armed counts the armed deadlines. A deadline that fires uses it to check that it is still the
	// latest one.
	armed uint64
	// retryAfter is the wait before a failed rollback at the deadline is repeated. Zero means one
	// minute. Tests set it.
	retryAfter time.Duration
	// timeout limits a rollback at the deadline. Zero means trialRollbackTimeout. Tests set it.
	timeout time.Duration
	// ctx is the parent context of all trial rollbacks. It ends when chalkd stops. ResumeTrial sets
	// it, and nil means context.Background.
	ctx context.Context
}

// arm stops the previous deadline and calls fire after the given time, or at once if that is not
// positive. fire gets the number of deadlines armed so far, including this one.
func (d *trialDeadline) arm(after time.Duration, fire func(armed uint64)) {
	if d.timer != nil {
		d.timer.Stop()
	}
	d.armed++
	armed := d.armed
	d.timer = time.AfterFunc(after, func() { fire(armed) })
}

// stop stops the deadline. If it has already fired and is waiting for the locks, it will find that
// it was stopped.
func (d *trialDeadline) stop() {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.armed++
}

// current reports whether armed is the number of the latest deadline and chalkd has not stopped
// since.
func (d *trialDeadline) current(armed uint64) bool {
	return armed == d.armed && (d.ctx == nil || d.ctx.Err() == nil)
}

// retry returns the wait before a failed rollback at a trial's deadline is repeated.
func (d *trialDeadline) retry() time.Duration {
	if d.retryAfter > 0 {
		return d.retryAfter
	}
	return time.Minute
}

// rollbackContext returns the context for a rollback at a trial's deadline, or for the delivery
// that finishes a trial. Neither belongs to a request, so the context has its own timeout and also
// ends when chalkd stops.
func (d *trialDeadline) rollbackContext() (context.Context, context.CancelFunc) {
	timeout := d.timeout
	if timeout <= 0 {
		timeout = trialRollbackTimeout
	}
	parent := d.ctx
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, timeout)
}

// finishTrial ends a trial whose slot already runs the config from before it. It first delivers
// that config again, which catches up on anything a failed delivery left undone, such as a restart.
// The effects find this out by comparing with the baseline that delivery left. Only then is the
// record removed. If the delivery or the removal fails, the trial stays open and the deadline tries
// again. The caller holds s.mu and s.upgrading.
func (s *Server) finishTrial(r trialRecord) error {
	log.Printf("the node runs config %s from before the trial of config %s; delivering it again to end the trial", r.Previous, r.Version)
	ctx, cancel := s.trial.rollbackContext()
	defer cancel()
	if _, err := s.redeliver(ctx); err != nil {
		s.keepTrial(r, err, true)
		return fmt.Errorf("the node runs config %s from before the trial of config %s, but delivering it again, which ends the trial, failed: %w; the trial stays open, and chalkd tries again each minute", r.Previous, r.Version, err)
	}
	if err := s.endTrial(); err != nil {
		log.Printf("remove the record of the ended trial of config %s: %v; trying again in %v", r.Version, err, s.trial.retry())
		s.armTrial(r, s.trial.retry())
		return fmt.Errorf("remove the record of the ended trial of config %s: %w", r.Version, err)
	}
	log.Printf("the trial of config %s ended: the node runs config %s", r.Version, r.Previous)
	return nil
}

// keepTrial keeps the trial r open after its rollback at the deadline, or the delivery that
// finishes it, failed with err. It records the error, the number of attempts and whether the node
// was changed, and arms the deadline for the next attempt. The caller holds s.mu.
func (s *Server) keepTrial(r trialRecord, err error, changed bool) {
	log.Printf("the rollback of config %s failed: %v; trying again in %v", r.Version, err, s.trial.retry())
	r.Error, r.Attempts, r.Changed = err.Error(), r.Attempts+1, r.Changed || changed
	if werr := writeTrial(s.Paths.StateDir, r); werr != nil {
		log.Printf("record the failed rollback: %v", werr)
	}
	s.armTrial(r, s.trial.retry())
}

// armTrial makes the trial expire after the given time, or at once if that is not positive. The
// caller holds s.mu.
//
// The deadline in the record is wall-clock time, so it still applies after chalkd restarts. The
// timer uses the monotonic clock, so a later change of the system clock does not move it. When
// chalkd starts again, it arms the timer from the recorded deadline.
func (s *Server) armTrial(r trialRecord, after time.Duration) {
	s.trial.arm(after, func(armed uint64) { s.expireTrial(r.Version, r.Deadline, armed) })
}

// expireTrial handles the deadline of the trial of version, and rolls the config back through
// rollbackConfig. It does nothing if this deadline (armed) was stopped or replaced by a later one,
// or if the trial was confirmed, rolled back or replaced in the meantime.
//
// If the slot already runs the config from before the trial, it finishes the trial. If the slot
// runs neither config, it removes the record. If the rollback fails or exceeds
// trialRollbackTimeout, the trial stays open and the rollback is repeated.
//
// It takes s.upgrading before s.mu. Handlers that hold s.mu only use TryLock on s.upgrading, so
// there is no deadlock.
func (s *Server) expireTrial(version string, deadline time.Time, armed uint64) {
	s.upgrading.Lock()
	defer s.upgrading.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.upgradingBy.hold("the rollback at a trial's deadline")()
	// If chalkd has stopped, the next start handles the trial. The stop must not be recorded as a
	// failed rollback.
	if !s.trial.current(armed) {
		return
	}
	r, open, err := readTrial(s.Paths.StateDir)
	switch {
	case err != nil:
		log.Printf("read the record of the config's trial: %v; trying again in %v", err, s.trial.retry())
		s.armTrial(trialRecord{Version: version, Deadline: deadline}, s.trial.retry())
		return
	case !open || r.Version != version || !r.Deadline.Equal(deadline):
		return
	}
	_, st, serr := r.state(s.Loader.Slots)
	switch d := decideTrial(trialExpired, r, st, serr, time.Now()); d.action {
	case trialRetry:
		s.keepTrial(r, fmt.Errorf("read the config of the trial's slot: %w", d.err), false)
		return
	case trialFinish:
		// finishTrial logs a failure and arms the retry.
		_ = s.finishTrial(r)
		return
	case trialDrop:
		err = s.dropLostTrial(r)
	case trialRollBack:
		log.Printf("config %s was not confirmed by its trial's deadline; rolling back to config %s", r.Version, r.Previous)
		ctx, cancel := s.trial.rollbackContext()
		_, changed, rerr := s.rollbackConfig(ctx, r.Previous, storedTrialRollback)
		cancel()
		if rerr != nil {
			s.keepTrial(r, rerr, changed)
			return
		}
		err = s.endTrial()
	}
	// This deadline has fired, so arm a new one if the record could not be removed.
	if err != nil {
		log.Printf("remove the record of the config's trial: %v; trying again in %v", err, s.trial.retry())
		s.armTrial(r, s.trial.retry())
	}
}

// ResumeTrial settles a trial that was recorded before chalkd started. A trial past its deadline is
// rolled back at once. If the record cannot be read, it stays, and every change is refused until
// RollbackConfig removes it. If there is no record, a leftover copy of the staged image's slot is
// removed.
//
// ctx ends when chalkd stops, and from now on it also ends the rollbacks of trials. If it ends
// before ResumeTrial has the locks, the next start handles the trial.
//
// chalkd calls ResumeTrial in normal mode after it starts serving, so that the node stays
// reachable. Until it returns, upgrades and image rollbacks are refused with ABORTED, and requests
// that need s.mu wait. Status does not wait.
func (s *Server) ResumeTrial(ctx context.Context) {
	// chalkd is already serving, so an upgrade or an image rollback may take s.upgrading first. It
	// is then either refused because of the record, or finishes a trial that has ended. In the
	// second case its context does not end when chalkd stops, because s.trial.ctx is not set yet.
	s.upgrading.Lock()
	defer s.upgrading.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.upgradingBy.hold("the resumption of a config's trial")()
	if ctx.Err() != nil {
		return
	}
	s.trial.ctx = ctx
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		log.Printf("read the record of the config's trial: %v; keeping it, so the node takes no change until a rollback removes it", err)
		return
	}
	if !open {
		removeStagedCopy(s.Paths.StateDir)
		return
	}
	log.Printf("config %s is on trial until %s", r.Version, r.Deadline.UTC().Format(time.RFC3339))
	// settleTrial logs a failure and arms the retry.
	_, _ = s.settleTrial(r, trialStarted)
}

// RestoreTrialAtBoot rolls back an open trial before chalkos-config applies the slot, by swapping
// the slot's config with its previous one. Every boot ends a trial, so resetting the machine undoes
// a config that cut the node off.
//
// If the trial was never applied or already rolled back, the slot stays as it is and the record is
// removed. If the slot cannot be read or restored, the record stays and its deadline is set to the
// time of the boot, so that chalkd rolls back as soon as it starts.
//
// If the record cannot be read, it stays, and the node takes no change until RollbackConfig removes
// it. If there is no record, a leftover copy of the staged image's slot is removed.
func RestoreTrialAtBoot(stateDir, slots string) error {
	r, open, err := readTrial(stateDir)
	if err != nil {
		return err
	}
	if !open {
		removeStagedCopy(stateDir)
		return nil
	}
	dir, st, err := r.state(slots)
	if err != nil {
		return expireAtBoot(stateDir, r, fmt.Errorf("read the config of the trial's slot: %w", err))
	}
	switch st {
	case trialApplied:
		if err := slot.RestorePrevious(dir); err != nil {
			return expireAtBoot(stateDir, r, fmt.Errorf("restore config %s from before the trial of config %s: %w", r.Previous, r.Version, err))
		}
		log.Printf("the trial of config %s was open at boot; restored config %s", r.Version, r.Previous)
	case trialLost:
		log.Printf("the trial of config %s was open at boot, but its slot runs neither it nor config %s", r.Version, r.Previous)
	}
	if err := removeTrialRecord(stateDir); err != nil {
		return err
	}
	removeStagedCopy(stateDir)
	return nil
}

// expireAtBoot sets the deadline of the trial r to now, because the boot could not end the trial.
// chalkd then rolls it back as soon as it starts. It returns err, the reason the boot failed to end
// it, joined with any error from writing the record.
func expireAtBoot(stateDir string, r trialRecord, err error) error {
	r.Deadline = time.Now()
	if werr := writeTrial(stateDir, r); werr != nil {
		return errors.Join(err, fmt.Errorf("move the trial's deadline to now: %w", werr))
	}
	return err
}
