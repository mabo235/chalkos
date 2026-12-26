package chalkd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// stagedImage returns the root hash of the image in the inactive slot that the node keeps a config
// slot for, or nil if there is none. The image may be staged or active (booting next). Everything
// that reads or writes its config treats the two alike. A node whose only config slot is the
// running image's has no staged image, whatever is on the ESP.
func (s *Server) stagedImage() ([]byte, error) {
	sl, ok, err := s.stagedEntry()
	if err != nil || !ok {
		return nil, err
	}
	return sl.entry.RootHash, nil
}

// secondSlot is the image in the inactive slot, as found by stagedEntry. If the image is active,
// entry is the one that boots it next. Otherwise entry is the staged UKI. booted is the entry the
// node booted.
type secondSlot struct {
	entry, booted esp.Entry
	active        bool
}

// knownGood reports whether the image is the node's known-good image, as decided by
// upgrade.KnownGood. That is an active image, staged by a rollback from a boot that was not found
// healthy. An image that is staged but not active is never known-good.
func (sl secondSlot) knownGood() bool {
	return sl.active && upgrade.KnownGood(sl.entry, sl.booted)
}

// stagedEntry finds the image in the inactive slot for stagedImage. It looks for an entry that
// boots next instead of the booted one, then for a UKI under its staged name. It returns false if
// there is neither.
func (s *Server) stagedEntry() (secondSlot, bool, error) {
	// A container always runs the image it was started from, so it has no staged image.
	if s.Container {
		return secondSlot{}, false, nil
	}
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		return secondSlot{}, false, err
	}
	hashes, err := slot.List(s.Loader.Slots)
	if err != nil {
		return secondSlot{}, false, err
	}
	if !slices.ContainsFunc(hashes, func(h []byte) bool { return !bytes.Equal(h, running) }) {
		return secondSlot{}, false, nil
	}
	entries, err := esp.Entries(s.Paths.ESP)
	if err != nil {
		return secondSlot{}, false, err
	}
	booted, err := upgrade.Booted(entries, s.Paths.EFIVars, running)
	if err != nil {
		return secondSlot{}, false, err
	}
	imageID := readOSRelease(s.Paths.OSRelease)["IMAGE_ID"]
	if e, ok := esp.StagedEntry(entries, imageID, booted); ok {
		return secondSlot{entry: e, booted: booted, active: true}, true, nil
	}
	e, ok, err := esp.Staged(s.Paths.ESP, imageID)
	if err != nil || !ok {
		return secondSlot{}, false, err
	}
	return secondSlot{entry: e, booted: booted}, true, nil
}

// keepsKnownGood refuses new config for the image with the root hash if it is the node's known-good
// image, which must boot with the config it last ran. text is the delivered config. It passes if it
// is the config the image already has, or if it is empty. The result reports whether the image is
// the known-good one. The caller holds s.mu.
func (s *Server) keepsKnownGood(rootHash []byte, text string) (bool, error) {
	sl, ok, err := s.stagedEntry()
	if err != nil {
		return false, fmt.Errorf("find the staged image: %w", err)
	}
	if !ok || !bytes.Equal(sl.entry.RootHash, rootHash) || !sl.knownGood() {
		return false, nil
	}
	if text == "" {
		return true, nil
	}
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		return true, rpc.Errorf(connect.CodeInvalidArgument, "parse the config: %w", err)
	}
	version, err := config.Hash(docs)
	if err != nil {
		return true, rpc.Errorf(connect.CodeInvalidArgument, "hash the config: %w", err)
	}
	held, err := slot.Version(slot.Dir(s.Loader.Slots, rootHash))
	if err != nil {
		return true, fmt.Errorf("read the staged image's config slot: %w", err)
	}
	if version != held {
		return true, rpc.Errorf(connect.CodeFailedPrecondition, "the image %x staged to boot next is the one the node falls back to while the boot of %s is not found healthy; its config stays as it last ran until that boot is found healthy", rootHash, sl.booted.File)
	}
	return true, nil
}

// applyStaged writes the request's config to the config slot of the image in the inactive slot,
// whether that image is staged or active. The image's checker first checks the config against the
// running config and the machine. Storage changes use the request's fallback secret. Nothing
// changes for the running image.
//
// With dry_run, it returns the plan and changes nothing. Without a staged image, the config is kept
// as the pending config for the next upgrade. With a staged image, an existing pending config is
// not touched. The caller holds s.mu.
func (s *Server) applyStaged(ctx context.Context, m *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	if m.Config == "" || m.Materials != nil || len(m.NodeCertificate) > 0 || len(m.NodeKey) > 0 || m.Trust != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "a request for the staged image delivers config alone, with the fallback secret: the materials, the certificates and the cluster CAs are the node's")
	}
	docs, err := config.Parse(strings.NewReader(m.Config))
	if err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "parse the config: %w", err)
	}
	staged, err := s.stagedImage()
	if err != nil {
		return nil, fmt.Errorf("find the staged image: %w", err)
	}
	if staged == nil {
		return s.holdPending(m, docs)
	}
	knownGood, err := s.keepsKnownGood(staged, m.Config)
	if err != nil {
		return nil, err
	}
	// The version currently in the slot, which a dry run reports as replaced.
	var held string
	if m.DryRun {
		if held, err = slot.Version(slot.Dir(s.Loader.Slots, staged)); err != nil {
			return nil, fmt.Errorf("read the staged image's config slot: %w", err)
		}
	}
	// Delivering the known-good image's own config again changes nothing.
	if knownGood {
		resp := &nodev1.ApplyConfigResponse{}
		if m.DryRun {
			resp.Plan = &nodev1.Plan{Version: held, Replaces: held}
		}
		return resp, nil
	}
	platform := readOSRelease(s.Paths.OSRelease)["CHALKOS_PLATFORM"]
	// A dry run lets the image check the config like a real delivery, but stops before the machine
	// or the slot changes.
	if m.DryRun {
		var w slotWrite
		if err := s.imageSlots().Read(ctx, staged, func(st imageStore, system string) error {
			var err error
			w, err = s.planSlot(ctx, st, system, platform, staged, docs, m.FallbackSecret, nil)
			return err
		}); err != nil {
			return nil, err
		}
		resp := &nodev1.ApplyConfigResponse{Plan: &nodev1.Plan{Version: w.next.Version, Replaces: held}, Warnings: w.warnings}
		resp.Changes = append(resp.Changes, storageChanges(w.machine.changes)...)
		return resp, nil
	}
	recorded, _, err := s.recorded()
	if err != nil {
		return nil, err
	}
	var warnings []string
	if err := s.imageSlots().Read(ctx, staged, func(st imageStore, system string) error {
		var err error
		warnings, err = s.writeSlot(ctx, st, system, platform, staged, docs, m.FallbackSecret)
		return err
	}); err != nil {
		return nil, err
	}
	log.Printf("the image %x staged in the inactive slot has new config", staged[:6])
	after, _, err := s.recorded()
	if err != nil {
		return nil, err
	}
	resp := &nodev1.ApplyConfigResponse{Warnings: warnings}
	resp.Changes = append(resp.Changes, storageChanges(storage.Changes(recorded, after))...)
	return resp, nil
}

// secondWrite is what a delivery to the running image writes besides the running slot. If there is
// an image in the inactive slot, it is that image's config slot, which the image checks first.
// Otherwise it is the pending config, which is not checked until the next upgrade. Neither is set
// for a delivery without config, or on a node that has neither.
type secondWrite struct {
	// image is the root hash of the staged image. slot is its new config slot, after the image's
	// checker passed it. held is the version in the slot until then.
	image []byte
	slot  slotWrite
	held  string
	// pending is the version of the pending config that the delivery replaces. next is its
	// replacement, the config as delivered.
	pending string
	next    slot.Stored
	// warnings say what the delivery does not change, which is the config of the known-good image.
	warnings []string
	// rollback is set for a config rollback. A write that fails is then a warning, because the
	// running image is rolled back already. A second rollback would undo that.
	rollback bool
}

// planSecond plans the secondWrite of the delivery d before anything changes. If the staged image
// refuses the config, the whole delivery is refused.
//
// A known-good image keeps the config it last ran, so it is treated as if there were no staged
// image, and the pending config is replaced instead.
//
// The changes of d are made first and those of the staged image on top of them. The staged image
// therefore checks the config against the storage as d leaves it. The caller holds s.mu and
// s.upgrading.
func (s *Server) planSecond(ctx context.Context, d *delivery) (secondWrite, error) {
	if d.keep {
		return secondWrite{}, nil
	}
	sl, ok, err := s.stagedEntry()
	if err != nil {
		return secondWrite{}, fmt.Errorf("find the staged image: %w", err)
	}
	if !ok || sl.knownGood() {
		var w secondWrite
		if ok {
			w.warnings = []string{fmt.Sprintf("the image %x staged to boot next is the one the node falls back to while the boot of %s is not found healthy; its config stays as it last ran", sl.entry.RootHash[:6], sl.booted.File)}
		}
		if w.pending, err = slot.Version(slot.Pending(s.Loader.Slots)); err != nil {
			return secondWrite{}, fmt.Errorf("read the pending config's version: %w", err)
		}
		if w.pending != "" {
			w.next = slot.Stored{Delivered: d.stored.Delivered, Version: d.stored.Version}
		}
		return w, nil
	}
	staged := sl.entry.RootHash
	held, err := slot.Version(slot.Dir(s.Loader.Slots, staged))
	if err != nil {
		return secondWrite{}, fmt.Errorf("read the staged image's config slot: %w", err)
	}
	recorded := d.machine.recorded
	if len(d.machine.changes) > 0 {
		recorded = d.machine.section
	}
	platform := readOSRelease(s.Paths.OSRelease)["CHALKOS_PLATFORM"]
	var w slotWrite
	if err := s.imageSlots().Read(ctx, staged, func(st imageStore, system string) error {
		var err error
		w, err = s.planSlot(ctx, st, system, platform, staged, d.stored.Delivered, d.msg.FallbackSecret, &recorded)
		return err
	}); err != nil {
		return secondWrite{}, s.stagedRefusal(staged, err, d.msg.FallbackSecret)
	}
	return secondWrite{image: staged, slot: w, held: held}, nil
}

// stagedRefusal wraps err, the staged image's refusal, into the refusal of the delivery. secret is
// the request's fallback secret.
//
// chalkctl sends the secret only if the running image's storage needs it. A staged image that adds
// an encrypted volume of its own is then refused with the reason NO_FALLBACK_SECRET. In that case
// the error suggests config apply --staged with the secrets file.
func (s *Server) stagedRefusal(staged []byte, err error, secret string) error {
	var hint string
	if secret == "" && client.IsReason(err, storage.ReasonNoFallbackSecret) {
		hint = fmt.Sprintf("; the staged image's storage enrolls the fallback secret on a volume the running image's does not, and chalkctl sends the secret for the running image's storage alone: chalkctl config apply --staged %s --secrets FILE delivers the config to the staged image with the secret", s.nodeName())
	}
	return fmt.Errorf("the image %x staged in the inactive slot: %w%s", staged[:6], err, hint)
}

// write carries out the plan of planSecond after the running image applied version, and adds the
// result to resp. The caller holds s.mu.
//
// If a write fails, the slot or the pending config stays as it was and the delivery fails. The
// error lists what was done so far, including volumes the staged image's storage change recorded
// before it failed. The running image still runs the config, and sending the delivery again writes
// the rest. A rollback does not fail but warns.
//
// The staged image's storage changes are made and recorded in storage.json before its slot is
// written. A boot only sets up volumes that storage.json records, so the slot never refers to a
// volume that does not exist. The worst case is a recorded volume that no slot uses yet. Every boot
// mounts it, and a repeated delivery finds it already made.
func (w secondWrite) write(ctx context.Context, s *Server, version, secret string, resp *nodev1.ApplyConfigResponse) error {
	resp.Warnings = append(resp.Warnings, w.warnings...)
	// failed reports err. what says what the write left behind, and again is the verb for repeating
	// it.
	failed := func(what, again string, err error) error {
		if w.rollback {
			warning := fmt.Sprintf("the node runs config %s again, %s: %v; the next chalkctl config apply writes its config there too", version, what, err)
			log.Print(warning)
			resp.Warnings = append(resp.Warnings, warning)
			return nil
		}
		return fmt.Errorf("the node runs config %s%s, %s: %w; deliver the config again to %s it", version, didOf(resp), what, err, again)
	}
	switch {
	case w.image != nil:
		// The running image has already made its changes to the machine. planSecond planned the
		// staged image's changes on top of them.
		mc, err := s.machineChanges(w.slot.machine.section)
		if err == nil {
			err = s.applyMachine(ctx, mc, secret)
			made := mc.changes
			if err != nil {
				made = s.recordedSince(mc.recorded)
			}
			resp.Changes = append(resp.Changes, storageChanges(made)...)
		}
		if err == nil {
			if err = slot.Write(slot.Dir(s.Loader.Slots, w.image), w.slot.next); err != nil {
				err = fmt.Errorf("store the config: %w", err)
			}
		}
		if _, ok := errors.AsType[*slot.ReplacedError](err); ok {
			return failed(fmt.Sprintf("and the config slot of the image %x staged in the inactive slot holds config %s, but its write failed after", w.image[:6], w.slot.next.Version), "write", err)
		}
		if err != nil {
			return failed(fmt.Sprintf("but writing the config slot of the image %x staged in the inactive slot failed, so it keeps config %s", w.image[:6], cmp.Or(w.held, "none")), "write", err)
		}
		log.Printf("the image %x staged in the inactive slot has config %s too", w.image[:6], w.slot.next.Version)
		resp.Warnings = append(resp.Warnings, w.stagedWarnings()...)
		resp.Staged = &nodev1.StagedSlot{Version: w.slot.next.Version, Replaces: w.held}
	case w.pending != "":
		p, err := s.storePending(w.next)
		if _, ok := errors.AsType[*slot.ReplacedError](err); ok {
			return failed(fmt.Sprintf("and the pending config %s is replaced with it, but storing it failed after", w.pending), "store", err)
		}
		if err != nil {
			return failed(fmt.Sprintf("but replacing the pending config %s with it failed, so it stays", w.pending), "replace", err)
		}
		resp.Pending = p
	}
	return nil
}

// recordedSince returns the changes in storage.json since recorded, which was read before a change
// that failed.
//
// A change records all its volumes at once, after making them. If it fails before that, none are
// listed. If it fails later, for example because a new volume's units do not start, all are listed.
// A partition that was made but not recorded is not listed, and repeating the change finds it
// already made. If the record cannot be read, the error is logged and nothing is listed.
func (s *Server) recordedSince(recorded storage.Section) []storage.Change {
	after, _, err := s.recorded()
	if err != nil {
		log.Printf("read what the failed storage change recorded: %v", err)
		return nil
	}
	return storage.Changes(recorded, after)
}

// didOf describes what a delivery with the response resp did, for an error that replaces the
// response. It lists storage changes, restarted units and warnings in parentheses after a space. It
// returns "" if there are none.
func didOf(resp *nodev1.ApplyConfigResponse) string {
	var did []string
	for _, c := range resp.Changes {
		did = append(did, fmt.Sprintf("volume %s: %s", c.Volume, c.Reason))
	}
	for _, u := range resp.RestartedUnits {
		did = append(did, "restarted "+u)
	}
	for _, w := range resp.Warnings {
		did = append(did, "warning: "+w)
	}
	if len(did) == 0 {
		return ""
	}
	return " (" + strings.Join(did, "; ") + ")"
}

// plan adds to resp, the response of a dry run, what write would write. That is the staged image's
// slot and the storage changes of its config, or the pending config.
func (w secondWrite) plan(resp *nodev1.ApplyConfigResponse) {
	resp.Warnings = append(resp.Warnings, w.warnings...)
	switch {
	case w.image != nil:
		resp.Changes = append(resp.Changes, storageChanges(w.slot.machine.changes)...)
		resp.Warnings = append(resp.Warnings, w.stagedWarnings()...)
		resp.Staged = &nodev1.StagedSlot{Version: w.slot.next.Version, Replaces: w.held}
	case w.pending != "":
		resp.Pending = &nodev1.PendingConfig{Version: w.next.Version}
	}
}

// stagedWarnings returns the warnings of the staged image's check, each with the image it is about.
func (w secondWrite) stagedWarnings() []string {
	var out []string
	for _, warning := range w.slot.warnings {
		out = append(out, fmt.Sprintf("the image %x staged in the inactive slot: %s", w.image[:6], warning))
	}
	return out
}

// stagedVersion returns the config version in the slot of the image that boot reports as staged, or
// "" if there is none.
func (s *Server) stagedVersion(boot *nodev1.BootStatus) (string, error) {
	if boot.GetStaged() == nil {
		return "", nil
	}
	v, err := slot.Version(slot.Dir(s.Loader.Slots, boot.GetStaged().GetRootHash()))
	if err != nil {
		return "", fmt.Errorf("read the staged config's version: %w", err)
	}
	return v, nil
}
