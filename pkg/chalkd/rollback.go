package chalkd

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// RollbackConfig delivers the running image's previous config again. Like ApplyConfig, it is
// refused during an upgrade, because an upgrade writes config slots too.
//
// During a trial, it accepts only the config from before the trial, and ends the trial. If a failed
// rollback at the deadline already wrote that config to the slot, the config is delivered again to
// finish that rollback.
//
// If the trial's record cannot be read, RollbackConfig rolls back to the requested version, or
// delivers it again if the slot already has it. It then removes the record.
func (s *Server) RollbackConfig(ctx context.Context, req *nodev1.RollbackConfigRequest) (*nodev1.RollbackConfigResponse, error) {
	version := req.Version
	if version == "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request names no version to roll back to")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.upgrading.TryLock() {
		return nil, rpc.Errorf(connect.CodeAborted, "an upgrade, an image rollback or the rollback at a trial's deadline is running; roll back once it ended")
	}
	defer s.upgrading.Unlock()
	defer s.muBy.hold("a config rollback")()
	defer s.upgradingBy.hold("a config rollback")()
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, err
	}
	r, open, err := readTrial(s.Paths.StateDir)
	if err != nil {
		// An unreadable record makes the node refuse every other change. A rollback can end any
		// trial, so it removes the record after the config was rolled back. If the slot already has
		// the requested version, a rollback at the deadline failed after it wrote the slot.
		// Delivering the config again finishes it.
		log.Printf("read the record of the config's trial: %v; removing it once the config is rolled back", err)
		resp, err := s.rollbackOrRedeliver(ctx, version)
		if err != nil {
			return nil, err
		}
		return s.endTrialRolledBack(resp, "every change is refused until a rollback removes it"), nil
	}
	if !open {
		// A rollback on the console needs no admin, so it changes only the running image. Only an
		// admin's delivery may write the staged image's slot or the pending config.
		how := storedRollback
		if onConsole(ctx) {
			how = storedPlain
		}
		resp, _, err := s.rollbackConfig(ctx, version, how)
		if err != nil {
			return nil, err
		}
		return rollbackResponse(resp), nil
	}
	if version != r.Previous {
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "config %s is on trial, so a rollback delivers config %s from before it, not %s", r.Version, r.Previous, version)
	}
	var resp *nodev1.ApplyConfigResponse
	if _, st, serr := r.state(s.Loader.Slots); serr == nil && st == trialEnded {
		log.Printf("the node runs config %s from before the trial of config %s; delivering it again to finish the rollback", r.Previous, r.Version)
		resp, err = s.redeliver(ctx)
	} else {
		resp, _, err = s.rollbackConfig(ctx, version, storedTrialRollback)
	}
	if err != nil {
		return nil, err
	}
	return s.endTrialRolledBack(resp, "Status shows the trial until the next delivery, upgrade or image rollback, the trial's deadline or chalkd's next start removes the record"), nil
}

// rollbackOrRedeliver rolls the config back to version, or delivers it again if the running image's
// slot already has it. The caller holds s.mu and s.upgrading.
func (s *Server) rollbackOrRedeliver(ctx context.Context, version string) (*nodev1.ApplyConfigResponse, error) {
	if _, running, err := s.runningVersion(); err == nil && running == version {
		log.Printf("the node runs config %s already; delivering it again", version)
		return s.redeliver(ctx)
	}
	resp, _, err := s.rollbackConfig(ctx, version, storedPlain)
	return resp, err
}

// endTrialRolledBack ends the trial after a requested rollback, described by resp, succeeded and
// the node has its earlier config back. If the trial's record cannot be removed, the response gets
// a warning, with after as the consequence. The caller holds s.mu.
func (s *Server) endTrialRolledBack(resp *nodev1.ApplyConfigResponse, after string) *nodev1.RollbackConfigResponse {
	if err := s.endTrial(); err != nil {
		log.Printf("end the trial: %v", err)
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("the config was rolled back, but the record of its trial could not be removed for good: %v; %s", err, after))
	} else {
		log.Print("the trial ended with the rollback")
	}
	return rollbackResponse(resp)
}

// rollbackResponse converts the response of a rollback's delivery to RollbackConfig's.
func rollbackResponse(resp *nodev1.ApplyConfigResponse) *nodev1.RollbackConfigResponse {
	return &nodev1.RollbackConfigResponse{Changes: resp.Changes, RestartedUnits: resp.RestartedUnits, Warnings: resp.Warnings}
}

// rollbackConfig delivers the previous config in the running image's slot, which must have this
// version. The config is translated again for the running image and goes through all steps of a
// delivery. The replaced config becomes the slot's previous one. Only the documents are rolled
// back. The cluster CAs, the node certificate and the flavor's payloads belong to the node and not
// to the slot.
//
// how says what else the rollback does. If the rollback fails, changed reports whether it had begun
// to change the node. The caller holds s.mu and s.upgrading.
func (s *Server) rollbackConfig(ctx context.Context, version string, how storedDelivery) (resp *nodev1.ApplyConfigResponse, changed bool, err error) {
	dir, err := s.Loader.Slot()
	if err != nil {
		return nil, false, fmt.Errorf("find the running image's config slot: %w", err)
	}
	prev, found, err := slot.ReadPrevious(dir)
	switch {
	case err != nil:
		return nil, false, fmt.Errorf("read the previous config: %w", err)
	case !found:
		return nil, false, rpc.Errorf(connect.CodeFailedPrecondition, "the node keeps no previous config of the running image: it keeps one once a delivery replaced the config the image was installed or upgraded with")
	case prev.Version != version:
		return nil, false, rpc.Errorf(connect.CodeFailedPrecondition, "the node's previous config is %s, not %s", prev.Version, version)
	}
	log.Printf("rolling back to the previous config %s", version)
	return s.deliverStored(ctx, prev, "the previous config", how)
}

// storedDelivery says what deliverStored does in addition to delivering a slot's config set to the
// running image.
type storedDelivery int

const (
	// storedPlain does nothing more. It is used in three cases: to deliver the running config
	// again, for the console's rollback, which needs no admin, and for the rollback of a trial
	// whose record cannot be read. That trial may have held back its second write.
	storedPlain storedDelivery = iota
	// storedRollback is a config rollback outside a trial. Like a delivery, it also writes the
	// config set to the staged image's slot or the pending config. If the staged image refuses the
	// set, or writing it fails, its slot stays as it is and the response has a warning. The running
	// image's rollback must not depend on the image that boots next.
	storedRollback
	// storedTrialRollback returns to the config from before an open trial, as given in the trial's
	// record. The image's rules that compare with the config on trial do not run, see
	// applyRequest.trialRollback. The staged image's slot and the pending config are not written,
	// because the trial held back that write.
	storedTrialRollback
)

// redeliver delivers the config that the running image's slot already has. It finishes a trial
// whose slot already has the earlier config again. The effects compare with the baseline of the
// partly failed delivery, so they make up for what it left undone, such as a restart or an output.
// The caller holds s.mu and s.upgrading.
func (s *Server) redeliver(ctx context.Context) (*nodev1.ApplyConfigResponse, error) {
	_, running, found, err := s.runningSlot()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "STATE holds no config of the running image")
	}
	resp, _, err := s.deliverStored(ctx, running, "the running config", storedPlain)
	return resp, err
}

// deliverStored delivers a config set from a slot to the running image, with all steps of a
// delivery, see rollbackConfig. what describes the set in a refusal. If the running slot already
// has the set, it is not written again. how says what else the delivery does. If the delivery
// fails, changed reports whether it had begun to change the node. Another delivery must then finish
// it.
func (s *Server) deliverStored(ctx context.Context, stored slot.Stored, what string, how storedDelivery) (resp *nodev1.ApplyConfigResponse, changed bool, err error) {
	name, err := s.name()
	if err != nil {
		return nil, false, err
	}
	t, schemas, err := s.runningTarget()
	if err != nil {
		return nil, false, err
	}
	next, err := check.Image{Schemas: schemas, Target: t}.Stored(name, stored.Delivered)
	if err != nil {
		return nil, false, rpc.Errorf(connect.CodeFailedPrecondition, "%s no longer suits the running image: %w", what, err)
	}
	d, err := s.planDelivery(ctx, applyRequest{identity: string(next.Identity), next: next, msg: &nodev1.ApplyConfigRequest{}, trialRollback: how == storedTrialRollback})
	if err != nil {
		return nil, false, err
	}
	defer d.staged.Discard()
	d.held = d.replaced == next.Version
	var w secondWrite
	if how == storedRollback {
		if w, err = s.planSecond(ctx, d); err != nil {
			log.Printf("the rollback leaves the staged image's config slot or the pending config as it is: %v", err)
			w = secondWrite{warnings: []string{fmt.Sprintf("the staged image's config slot or the pending config keeps the config it holds, not config %s: %v; chalkctl config apply --staged delivers config to it", next.Version, err)}}
		}
		w.rollback = true
	}
	r, started, err := d.commitWith(ctx, w)
	if err != nil {
		return nil, started, err
	}
	return r, false, nil
}

// RollbackImage makes the previous image boot next again, and reboots into it if requested. It
// works like an upgrade that does not write the image's store. It holds the same lock as an
// upgrade, so the two never write the ESP at the same time. An image whose config slot is no longer
// on STATE is refused first. It would boot without config, fail its health check and fall back.
func (s *Server) RollbackImage(ctx context.Context, m *nodev1.RollbackImageRequest) (*nodev1.RollbackImageResponse, error) {
	if len(m.RootHash) == 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request names no image to roll back to")
	}
	unlock, err := s.lockSlots(ctx, "an image rollback")
	if err != nil {
		return nil, err
	}
	defer unlock()
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(running, m.RootHash) {
		s.mu.Lock()
		kept := s.keepsSlot(m.RootHash)
		s.mu.Unlock()
		if !kept {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "STATE holds no config for the image %x, so it would boot without config", m.RootHash)
		}
	}
	// The record is written after the rollback's checks passed and before the rename that stages
	// the image. A refused rollback therefore keeps the last record. If the rename fails, the new
	// record does no harm, because Status shows it only while the node runs or stages the image.
	record := func() error {
		if err := atomicfile.WriteFile(filepath.Join(s.Paths.StateDir, rollbackRecord), []byte(hex.EncodeToString(m.RootHash)+"\n"), 0o644); err != nil {
			return fmt.Errorf("record the rollback: %w", err)
		}
		return nil
	}
	res, err := s.imageSlots().Reactivate(ctx, m.RootHash, record)
	if err != nil {
		log.Printf("rollback to %x failed: %v", m.RootHash, err)
		// domainCodes makes a refusal a failed precondition. A failure to read or change the disk
		// or the ESP is internal.
		return nil, fmt.Errorf("roll back: %w", err)
	}
	resp := &nodev1.RollbackImageResponse{AlreadyInstalled: res.AlreadyInstalled, AlreadyStaged: res.AlreadyStaged, Entry: res.Entry}
	switch {
	case res.AlreadyInstalled:
		log.Printf("%x runs already", m.RootHash)
		return resp, nil
	case res.AlreadyStaged:
		log.Printf("%x boots next already, as %s", m.RootHash, res.Entry)
	default:
		log.Printf("rolling back to %x, which boots next as %s", m.RootHash, res.Entry)
	}
	if m.Reboot {
		log.Printf("rebooting into %x", m.RootHash)
		resp.Rebooting = true
		s.rebootSoon()
	}
	return resp, nil
}

// rollbackRecord is the file with the root hash of the image that the last RollbackImage rolled
// back to. The path is relative to STATE's mount point.
const rollbackRecord = "chalkd/rollback"

// rolledBackTo returns the root hash in the rollback record. It returns nil if there is no record
// or if it cannot be read, which is logged. Status reports the record. It also lets a repeated
// rollback find its counted entry already staged, so without a readable record that repeat is
// refused.
func (s *Server) rolledBackTo() []byte {
	data, err := os.ReadFile(filepath.Join(s.Paths.StateDir, rollbackRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var h []byte
	if err == nil {
		h, err = hex.DecodeString(strings.TrimSpace(string(data)))
	}
	if err != nil {
		log.Printf("read the record of the last rollback: %v", err)
		return nil
	}
	return h
}

// forgetRollback removes the rollback record after an upgrade installed an image.
func (s *Server) forgetRollback() {
	if err := os.Remove(filepath.Join(s.Paths.StateDir, rollbackRecord)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("remove the record of the last rollback: %v", err)
	}
}

// keepsSlot reports whether STATE still has the config slot of the image with this root hash. The
// image needs it to boot with config.
func (s *Server) keepsSlot(rootHash []byte) bool {
	_, err := os.Lstat(slot.Dir(s.Loader.Slots, rootHash))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("look for the config slot of %x: %v", rootHash, err)
	}
	return err == nil
}
