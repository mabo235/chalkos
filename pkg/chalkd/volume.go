package chalkd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/node"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// machineChange compares a config slot's storage section with the machine's storage. It has the
// storage recorded in storage.json, the slot's section and the changes between them.
type machineChange struct {
	recorded, section storage.Section
	changes           []storage.Change
}

// machineChanges compares a slot's storage section with the machine's. It is used for every slot
// write of any image. All images share the machine's storage, and a slot's config may add to it but
// not undo it.
//
// A slot may lack a volume that another image's config added. That is only noticed when the slot is
// written again. Until then its image mounts the volume too, because every boot sets up what
// storage.json records and no boot removes a volume. The caller holds s.mu.
func (s *Server) machineChanges(section storage.Section) (machineChange, error) {
	// A container uses its host's disks, so there is nothing to change. STATE keeps the section
	// written by node state.
	if s.Container {
		return machineChange{recorded: section, section: section}, nil
	}
	recorded, _, err := s.recorded()
	if err != nil {
		return machineChange{}, err
	}
	return machineChange{recorded: recorded, section: section, changes: storage.Changes(recorded, section)}, nil
}

// applyMachine makes the additive changes in mc to the machine's storage and records them in
// storage.json. secret is the fallback secret for new encrypted volumes, which the rules have
// already checked. The caller holds s.mu.
func (s *Server) applyMachine(ctx context.Context, mc machineChange, secret string) error {
	if len(mc.changes) == 0 {
		return nil
	}
	return s.applyStorage(ctx, mc.recorded, mc.section, secret, mc.changes)
}

// applyStorage makes additive changes with node.Storage.Change. It first checks that the request
// has a fallback secret if a new encrypted volume needs one.
func (s *Server) applyStorage(ctx context.Context, recorded, section storage.Section, secret string, changes []storage.Change) error {
	if err := checkFallback(recorded, section, secret); err != nil {
		return err
	}
	ctx, cancel := storageContext(ctx)
	defer cancel()
	return storageFailed(s.storage().Change(ctx, recorded, section, secret, changes))
}

// storageTimeout limits a storage change, which no longer ends with its request.
const storageTimeout = 30 * time.Minute

// storageContext detaches ctx from the request for steps that change disks. If the client
// disconnects, wipefs, sfdisk, mkfs or systemd-cryptenroll must not be killed halfway. That could
// leave a partly written partition table, or a wiped volume that is still pinned.
func storageContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storageTimeout)
}

// storageChanges converts the changes to their API form.
func storageChanges(changes []storage.Change) []*nodev1.StorageChange {
	var out []*nodev1.StorageChange
	for _, c := range changes {
		out = append(out, &nodev1.StorageChange{Volume: c.Volume, Reason: c.Reason})
	}
	return out
}

// storageFailed sets the code of an error from a storage change. A failure of the node itself is
// internal. Anything else is a failed precondition.
func storageFailed(err error) error {
	switch {
	case err == nil:
		return nil
	case node.IsInternal(err):
		return err
	default:
		return rpc.Errorf(connect.CodeFailedPrecondition, "%w", err)
	}
}

// checkFallback refuses, before anything changes, if section adds an encrypted volume that needs
// the fallback secret and the secret is missing. The error has the reason
// storage.chalkos.dev/NO_FALLBACK_SECRET and the configRefused metadata.
func checkFallback(recorded, section storage.Section, secret string) error {
	if secret != "" {
		return nil
	}
	if name := enrolled(recorded, section); name != "" {
		return rpc.ConfigRefusedf(connect.CodeInvalidArgument, storage.ReasonNoFallbackSecret, "volume %s is encrypted and the node's fallback is %s, but %s", name, section.Fallback, storage.NoFallbackSecret)
	}
	return nil
}

// enrolled returns the first volume that section adds to recorded and that gets the fallback
// keyslot, or "" if there is none.
func enrolled(recorded, section storage.Section) string {
	if section.Fallback == storage.FallbackNone {
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(section.Volumes)) {
		if _, ok := recorded.Volumes[name]; !ok && section.Volumes[name].Encryption == storage.EncryptionTPM2 {
			return name
		}
	}
	return ""
}

func (s *Server) ResetVolume(ctx context.Context, m *nodev1.ResetVolumeRequest) (*nodev1.ResetVolumeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// An upgrade reads storage.json and the pins, which a reset writes. A trial's rollback must
	// find the node as it was before the trial, which a reset would change.
	if !s.upgrading.TryLock() {
		return nil, rpc.Errorf(connect.CodeAborted, "an upgrade, an image rollback or the rollback at a trial's deadline is running; reset the volume once it ended")
	}
	defer s.upgrading.Unlock()
	defer s.muBy.hold("a volume reset")()
	defer s.upgradingBy.hold("a volume reset")()
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, err
	}
	if err := s.refuseOnTrial("a volume reset", true); err != nil {
		return nil, err
	}
	if m.Config == "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request delivers no config, which defines the volume")
	}
	name, err := s.name()
	if err != nil {
		return nil, err
	}
	t, schemas, err := s.runningTarget()
	if err != nil {
		return nil, err
	}
	c, err := configure(name, m.Config, schemas, t)
	if err != nil {
		return nil, err
	}
	if err := s.resetVolume(ctx, name, m.Volume, c, m.FallbackSecret); err != nil {
		return nil, err
	}
	return &nodev1.ResetVolumeResponse{}, nil
}

// resetVolume wipes the volume name and creates it again as defined in next. next is the config
// translated for the running image on the node called node. The caller holds s.mu.
//
// The image's storage rules decide which changes a reset can carry out. After the wipe, the volume
// is created like a new one. The rules therefore compare the config with the recorded section
// without this volume, and must accept all of it. They also check the volume's disk and the
// fallback secret.
func (s *Server) resetVolume(ctx context.Context, node, name string, next slot.Stored, fallback string) error {
	d, err := s.parseIdentity(string(next.Identity))
	if err != nil {
		return err
	}
	recorded, pins, err := s.recorded()
	if err != nil {
		return err
	}
	v, ok := recorded.Volumes[name]
	if !ok {
		return rpc.Errorf(connect.CodeNotFound, "the node has no volume %s", name)
	}
	if name == storage.VarVolume {
		return rpc.Errorf(connect.CodeFailedPrecondition, "VAR holds the running node's data and cannot be reset while it runs")
	}
	nv, ok := d.section.Volumes[name]
	if !ok {
		return rpc.Errorf(connect.CodeFailedPrecondition, "the config no longer has volume %s; a reset recreates a volume, it does not remove one", name)
	}
	if nv.Disk != v.Disk {
		return rpc.Errorf(connect.CodeFailedPrecondition, "volume %s moves from disk %s to %s; a reset recreates a volume on its own disk only", name, v.Disk, nv.Disk)
	}
	without := recorded
	without.Volumes = maps.Clone(recorded.Volumes)
	delete(without.Volumes, name)
	set, err := s.Loader.Contract.Rules()
	if err != nil {
		return fmt.Errorf("the running image's rules: %w", err)
	}
	_, running, _, err := s.runningSlot()
	if err != nil {
		return err
	}
	nextDocs, runningDocs := config.Redact(next.Documents), config.Redact(running.Documents)
	f := s.factsFor(ctx, nextDocs, runningDocs, fallback)
	f.Override("recorded", jsonValue(without))
	storageRules := check.Image{ChangeRules: set.Of(config.StorageAPI)}
	if err := storageRules.Rules(rules.Input{Documents: nextDocs, Old: runningDocs, Node: node, Facts: f}); err != nil {
		if r, ok := errors.AsType[*check.Refusal](err); ok && len(r.Failures) > 0 {
			return fmt.Errorf("a reset of volume %s does not carry out the config: %w", name, err)
		}
		return err
	}
	// A reset only recreates its own volume. Changes to other volumes need a delivery, which writes
	// the config slot.
	changes := storage.Changes(without, d.section)
	for _, c := range changes {
		if c.Volume != name {
			return rpc.Errorf(connect.CodeFailedPrecondition, "the config also changes volume %s (%s), which a reset of volume %s does not carry out; deliver the config first", c.Volume, c.Reason, name)
		}
	}
	if err := checkFallback(without, d.section, fallback); err != nil {
		return err
	}

	ctx, cancel := storageContext(ctx)
	defer cancel()
	if err := storageFailed(s.storage().DeleteVolume(ctx, name, v, pins)); err != nil {
		return err
	}
	if err := s.applyStorage(ctx, without, d.section, fallback, changes); err != nil {
		return err
	}
	log.Printf("volume %s reset", name)
	return nil
}

// elsewhere adds a hint to err, the refusal of a config with the storage section section. The hint
// lists other images whose config slots have a volume that section lacks.
//
// It only covers volumes that the machine records but the running image's config never had. One of
// the listed images' configs added such a volume, through an upgrade or config apply --staged.
// Adding the volume to the refused config keeps it. The slot being written, writing, is not listed,
// because its config is about to be replaced. The caller holds s.mu.
func (s *Server) elsewhere(err error, section storage.Section, writing []byte) error {
	recorded, _, rerr := s.recorded()
	if rerr != nil {
		return err
	}
	_, running, found, rerr := s.runningSlot()
	if rerr != nil || !found {
		return err
	}
	ran, rerr := s.parseIdentity(string(running.Identity))
	if rerr != nil {
		return err
	}
	var notes []string
	for _, name := range slices.Sorted(maps.Keys(recorded.Volumes)) {
		if name == storage.VarVolume || hasVolume(section, name) || hasVolume(ran.section, name) {
			continue
		}
		if others := s.slotsNaming(name, writing); len(others) > 0 {
			notes = append(notes, fmt.Sprintf("the config of the image %s names volume %s", strings.Join(others, " and "), name))
		}
	}
	if len(notes) == 0 {
		return err
	}
	return fmt.Errorf("%w; %s", err, strings.Join(notes, "; "))
}

// slotsNaming lists the images whose config slots have the volume, by the first bytes of their root
// hashes. It leaves out the running image and writing.
func (s *Server) slotsNaming(name string, writing []byte) []string {
	runningHash, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		return nil
	}
	hashes, err := slot.List(s.Loader.Slots)
	if err != nil {
		return nil
	}
	var others []string
	for _, h := range hashes {
		if bytes.Equal(h, runningHash) || bytes.Equal(h, writing) {
			continue
		}
		held, found, err := slot.Read(slot.Dir(s.Loader.Slots, h))
		if err != nil || !found {
			continue
		}
		if d, err := s.parseIdentity(string(held.Identity)); err == nil && hasVolume(d.section, name) {
			others = append(others, fmt.Sprintf("%x", h[:6]))
		}
	}
	return others
}

func hasVolume(section storage.Section, name string) bool {
	_, ok := section.Volumes[name]
	return ok
}
