package chalkd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// Upgrade installs the streamed or pulled image with its config, stages it and activates it. With
// the header's stage_only, it stops after staging.
//
// It checks the image's platform, that the image boots its own store, and that the image's checker
// accepts the config. The image's name does not matter. It cannot tell whether an image is
// trustworthy. Without Secure Boot, an operator can run any image as root with STATE and VAR
// unsealed, because their keys are sealed only to PCR 7. Secure Boot limits upgrades to images
// signed for db.
//
// Config or a fallback secret needs the admin role, as in ApplyConfig. An operator may not deliver
// them to the running image, so they must not reach the next image either. Without config, the
// image gets the pending config, or else the running image's.
//
// A pulled image is fetched by the digest in the header, with the credentials of the config's
// Registry for that host. It is checked against the header like a streamed one.
func (s *Server) Upgrade(ctx context.Context, stream nodev1connect.NodeServiceUpgradeServerStream) (*nodev1.UpgradeResponse, error) {
	return s.upgrade(ctx, boundIdle(ctx, stream, s.idleBound()))
}

// upgrade handles the requests of an Upgrade stream. It reads and checks the header before it takes
// the slots' locks, so a client that sends nothing does not block others.
func (s *Server) upgrade(ctx context.Context, stream requests[*nodev1.UpgradeRequest]) (*nodev1.UpgradeResponse, error) {
	h, err := readHeader(stream, (*nodev1.UpgradeRequest).GetHeader, "upgrade")
	if err != nil {
		return nil, err
	}
	if role, _ := ctx.Value(roleKey{}).(pki.Role); (h.GetConfig() != "" || h.GetFallbackSecret() != "") && !role.Allows(pki.RoleAdmin) {
		return nil, rpc.Errorf(connect.CodePermissionDenied, "%s with config or a fallback secret needs the %s role; without them the node gives the image its pending config, else carries its own config over", nodev1connect.NodeServiceUpgradeProcedure, pki.RoleAdmin)
	}
	img := h.GetImage()
	switch {
	case img == nil:
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the header names no image")
	case img.GetBootLoader() != nil:
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "an upgrade carries no boot loader: it leaves the node's as it is")
	case h.GetStageOnly() && h.GetReboot():
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "an upgrade that stops once the image is staged does not reboot: the node boots a staged image only once ActivateImage activated it")
	}
	unlock, err := s.lockSlots(ctx, "an upgrade")
	if err != nil {
		return nil, err
	}
	defer unlock()
	header := imageHeader(img)
	// A known-good image that a rollback staged keeps the config it last ran, so new config for it
	// is refused. An upgrade without config cannot be refused for this. It only looks for a
	// known-good image on the ESP after Install found the image already staged.
	knownGood := func() (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.keepsKnownGood(img.GetRootHash(), h.GetConfig())
	}
	var keepsConfig bool
	if h.GetConfig() != "" {
		var err error
		if keepsConfig, err = knownGood(); err != nil {
			return nil, err
		}
	}
	parts := chunks(stream)
	if src := h.GetSource(); src != nil {
		ref := src.GetOci().GetReference()
		if ref == "" {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "the header's source names no image in a registry")
		}
		// The parts come from the registry.
		if err := noChunks(stream, "an upgrade"); err != nil {
			return nil, err
		}
		pull, err := s.pullParts(ctx, ref, header, h.GetConfig())
		if err != nil {
			return nil, fmt.Errorf("upgrade: %w", err)
		}
		defer pull.Close()
		parts = pull
		log.Printf("upgrading to %q with the root hash %x, pulled from %s", img.GetImageId(), img.GetRootHash(), ref)
	} else {
		log.Printf("upgrading to %q with the root hash %x", img.GetImageId(), img.GetRootHash())
	}
	res, staged, err := s.imageSlots().Install(ctx, header, h.GetConfig(), h.GetFallbackSecret(), h.GetStageOnly(), parts)
	if _, ok := errors.AsType[*upgrade.StagedError](err); ok {
		log.Printf("upgrade to %x failed: %v", img.GetRootHash(), err)
		// The image is staged with its config, as after a stage-only upgrade, and ActivateImage may
		// activate it later. So record its provenance, forget the rollback to the image it
		// replaced, and remove the pending config that its slot took or replaced. The error does
		// not mention the pending config, but Status does.
		s.recordImages(&header)
		s.forgetRollback()
		s.settlePending(staged, img.GetRootHash())
		// The code is the same as in ActivateImage. A refused activation is a failed precondition,
		// and an error reading or changing the disk or the ESP is internal. See domainCodes.
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	if err != nil {
		log.Printf("upgrade to %x failed: %v", img.GetRootHash(), err)
		// A refusal retired the image, so remove its config slot too.
		s.recordImages(nil)
		// Sending an image that is already staged only replaces its config. If the recheck refuses
		// that config, the image is retired as well. config apply --staged would have refused the
		// config and kept the image, so the error suggests it.
		//
		// If the recheck could not mount or read the store, the image is also retired, but no
		// config was refused, so there is no suggestion. All other failures say nothing about a
		// staged image. They happened before the recheck, wrote the image anew, or could not run
		// the check, which keeps the image.
		if retired, ok := errors.AsType[*upgrade.StagedRetiredError](err); ok {
			if _, ok := errors.AsType[*upgrade.CheckError](retired.Err); !ok {
				return nil, fmt.Errorf("upgrade: %w; the staged image was retired with it", err)
			}
			return nil, fmt.Errorf("upgrade: %w; the staged image was retired with it: chalkctl config apply --staged %s changes a staged image's config without retiring the image on a refusal", err, s.nodeName())
		}
		// A refused image is a failed precondition. An error receiving the image, or reading or
		// changing the disk or the ESP, is internal. See domainCodes.
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	s.recordImages(&header)
	// The image is staged or boots next, with the config from stageConfig. Remove the pending
	// config if the image took it or the upgrade's config replaced it. The slot was not written if
	// the node already runs the image, or if it is the known-good image, which keeps its config.
	// The pending config then stays.
	pending := s.settlePending(staged, img.GetRootHash())
	resp := &nodev1.UpgradeResponse{AlreadyInstalled: res.AlreadyInstalled, AlreadyStaged: res.AlreadyStaged, Entry: res.Entry, Active: res.Active, Pending: pending}
	if res.AlreadyInstalled {
		log.Printf("%x runs already", img.GetRootHash())
		return resp, nil
	}
	if res.AlreadyStaged && h.GetConfig() == "" {
		if keepsConfig, err = knownGood(); err != nil {
			return nil, err
		}
	}
	switch {
	case res.AlreadyStaged && keepsConfig:
		// Nothing changed, so keep the record of the rollback that staged the image.
		log.Printf("%x boots next already, as %s, with the config it last ran", img.GetRootHash(), res.Entry)
	case res.AlreadyStaged:
		s.forgetRollback()
		log.Printf("%x was in the inactive slot already, as %s; its config is replaced", img.GetRootHash(), res.Entry)
	default:
		// The upgrade staged a new image, so the record of an earlier rollback no longer applies.
		// An upgrade to the running image returns earlier and keeps that record.
		s.forgetRollback()
	}
	if !res.Active {
		log.Printf("%x is staged as %s; ActivateImage makes it boot next", img.GetRootHash(), res.Entry)
	}
	if h.Reboot {
		log.Printf("rebooting into %x", img.GetRootHash())
		resp.Rebooting = true
		s.rebootSoon()
	}
	return resp, nil
}

// stageConfig writes the config slot of the image an upgrade installs, through writeSlot. st is the
// image's store and rootHash its root hash. The config is text, or else the node's pending config,
// or else the documents of the running slot as delivered. secret is the fallback secret for new
// encrypted volumes.
//
// The returned config says which pending config the image took or replaced. Upgrade removes that
// one only after the image is staged, and activated unless the upgrade stops at staging. After a
// refusal it stays.
//
// stageConfig runs when the store is in the inactive slot and before the image is staged. It also
// runs for an image that is already in the slot.
func (s *Server) stageConfig(ctx context.Context, st imageStore, system, platform string, rootHash []byte, text, secret string) (imageConfig, error) {
	// ApplyConfig uses the same lock when it writes the slots and changes the machine.
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.upgradeConfig(text)
	if err != nil {
		return imageConfig{}, err
	}
	warnings, err := s.writeSlot(ctx, st, system, platform, rootHash, c.docs, secret)
	if _, ok := errors.AsType[*supersededError](err); ok {
		return imageConfig{}, err
	}
	if err != nil {
		return imageConfig{}, c.refused(err, s.nodeName())
	}
	logWarnings(rootHash, warnings)
	c.docs = nil
	return c, nil
}

// slotWrite is a checked config slot for an image that is not running, ready to be written. It also
// has the changes its storage makes to the machine, and the warnings of the image's check.
type slotWrite struct {
	next     slot.Stored
	machine  machineChange
	warnings []string
}

// planSlot checks docs, the config as delivered, for the slot of an image that is not running. st
// is the image's store and rootHash its root hash. It changes nothing. The caller holds s.mu.
//
// The image checks the config with its own chalkd, as it would when it runs. That covers its
// schemas, rules and renderers, the running slot's config, and its own facts about this node. Next,
// the image's delivery check runs from its store. chalkd then compares the slot's storage with the
// machine's.
//
// Config that chalkos-config could not apply is refused, because the boot would fail and fall back.
// Storage changes that need a reset or a reinstall are refused too.
//
// recorded is the storage that a delivery to the running image will record first. If it is set, the
// image checks against it and plans its changes on top of it. If it is nil, the storage recorded in
// STATE is used.
func (s *Server) planSlot(ctx context.Context, st imageStore, system, platform string, rootHash []byte, docs []config.Document, secret string, recorded *storage.Section) (slotWrite, error) {
	_, running, _, err := s.runningSlot()
	if err != nil {
		return slotWrite{}, err
	}
	name, err := s.name()
	if err != nil {
		return slotWrite{}, err
	}
	next, warnings, err := s.checkWithImage(ctx, st, system, platform, name, imageCheck{delivered: docs, old: running.Delivered, secret: secret, recorded: recorded, image: rootHash, writing: rootHash})
	if err != nil {
		return slotWrite{}, err
	}
	// The image's own delivery check runs from its store and gets the config as the image keeps it.
	src, err := imageHooks(st, system)
	if err != nil {
		return slotWrite{}, err
	}
	checked, err := s.checkDelivery(ctx, src, name, hook.Delivery{
		Phase: hook.PhaseStaged, Config: deliveryConfig(next.Version, next.Documents),
		Running: deliveryConfig(running.Version, running.Documents), Trust: s.heldTrust(),
	})
	if err != nil {
		return slotWrite{}, err
	}
	warnings = append(warnings, checked...)
	d, err := s.parseIdentity(string(next.Identity))
	if err != nil {
		return slotWrite{}, err
	}
	var mc machineChange
	if recorded != nil {
		mc = machineChange{recorded: *recorded, section: d.section, changes: storage.Changes(*recorded, d.section)}
	} else if mc, err = s.machineChanges(d.section); err != nil {
		return slotWrite{}, err
	}
	return slotWrite{next: next, machine: mc, warnings: warnings}, nil
}

// writeSlot writes docs to the config slot of an image that is not running, after planSlot passed
// them. It returns the warnings of the image's check.
//
// Storage changes such as a new volume are made now and recorded in storage.json. Every boot sets
// up what storage.json records, so the running image mounts the volume too. The running slot only
// takes the volume out again when it is next written. The caller holds s.mu.
//
// The image's check can take long. If the node accepted a newer fencing token during it, writeSlot
// changes nothing and returns a supersededError.
func (s *Server) writeSlot(ctx context.Context, st imageStore, system, platform string, rootHash []byte, docs []config.Document, secret string) ([]string, error) {
	w, err := s.planSlot(ctx, st, system, platform, rootHash, docs, secret, nil)
	if err != nil {
		return nil, err
	}
	if err := rpc.FenceStill(ctx); err != nil {
		return nil, &supersededError{err}
	}
	if err := s.applyMachine(ctx, w.machine, secret); err != nil {
		return nil, err
	}
	if err := slot.Write(slot.Dir(s.Loader.Slots, rootHash), w.next); err != nil {
		return nil, fmt.Errorf("store the image's config: %w", err)
	}
	log.Printf("the config %s of %x is stored", w.next.Version, rootHash)
	return w.warnings, nil
}

// supersededError is the refusal of a call whose fencing token is no longer the newest. It says
// nothing about the config or the image, so an image that is already staged stays.
type supersededError struct{ err error }

func (e *supersededError) Error() string { return e.err.Error() }
func (e *supersededError) Unwrap() error { return e.err }

// imageHeader converts the image in an install or upgrade header.
func imageHeader(h *nodev1.ImageHeader) upgrade.Header {
	return upgrade.Header{
		ImageID: h.GetImageId(), Platform: h.GetPlatform(), Architecture: h.GetArchitecture(),
		Image: storeslot.Image{RootHash: h.GetRootHash(), Store: headerPart(h.GetStore()), Verity: headerPart(h.GetHashTree())},
		UKI:   headerPart(h.GetUki()), BootLoader: headerPart(h.GetBootLoader()),
		Provenance: upgrade.Provenance{Revision: h.GetRevision(), Tag: h.GetTag()},
	}
}

// headerPart converts an image part from a header.
func headerPart(p *nodev1.ImagePart) imagepart.Part {
	return imagepart.Part{Size: int64(p.GetSize()), SHA256: p.GetSha256()}
}

// recordImages forgets every image that no UKI on the ESP boots any more. It removes such images
// from the record of installed images and removes their config slots. The staged image counts as
// bootable, and the running image's config slot always stays. If installed is set, it is the image
// an upgrade installed or found installed, and its provenance is added to the record.
//
// A failure does not fail the upgrade. A leftover slot or record does no harm, because a boot only
// loads its own image's slot, and the next upgrade cleans up again.
func (s *Server) recordImages(installed *upgrade.Header) {
	entries, err := esp.Entries(s.Paths.ESP)
	if err != nil {
		log.Printf("forget the images the ESP no longer boots: %v", err)
		return
	}
	// An image that is staged but not active has no boot entry yet. It needs its slot when it is
	// activated.
	staged, ok, err := esp.Staged(s.Paths.ESP, readOSRelease(s.Paths.OSRelease)["IMAGE_ID"])
	if err != nil {
		log.Printf("forget the images the ESP no longer boots: %v", err)
		return
	}
	if ok {
		entries = append(entries, staged)
	}
	var keep [][]byte
	for _, e := range entries {
		if e.RootHash != nil {
			keep = append(keep, e.RootHash)
		}
	}
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		log.Printf("keep the running image's config: %v", err)
		return
	}
	s.mu.Lock()
	err = slot.Retire(s.Loader.Slots, append(keep, running))
	s.mu.Unlock()
	if err != nil {
		log.Printf("retire the config slots of images the ESP no longer boots: %v", err)
	}
	path := filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord)
	images := upgrade.ReadImages(path)
	if installed != nil {
		images = images.Record(installed.RootHash, installed.Provenance, keep)
	} else {
		images = images.Keep(keep)
	}
	data, err := images.Encode()
	if err == nil {
		err = atomicfile.WriteFile(path, data, 0o644)
	}
	if err != nil {
		log.Printf("record the image's provenance: %v", err)
	}
}

// ActivateImage makes the staged image boot next. It takes the same lock as an upgrade and a
// rollback, so that only one of them writes the ESP at a time.
//
// It does not check the config, because the image's checker passed it before the image was staged.
// If STATE no longer has the image's config slot, it refuses. Without config, the image would fail
// its health check and fall back. Refusals are a failed precondition. An error reading or changing
// the disk or the ESP is internal.
func (s *Server) ActivateImage(ctx context.Context, req *nodev1.ActivateImageRequest) (*nodev1.ActivateImageResponse, error) {
	root := req.RootHash
	if len(root) == 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request names no image to activate")
	}
	unlock, err := s.lockSlots(ctx, "an image's activation")
	if err != nil {
		return nil, err
	}
	defer unlock()
	res, err := s.imageSlots().Activate(ctx, root)
	if err != nil {
		log.Printf("activation of %x failed: %v", root, err)
		return nil, fmt.Errorf("activate: %w", err)
	}
	switch {
	case res.AlreadyInstalled:
		log.Printf("%x runs already", root)
	case res.AlreadyStaged:
		log.Printf("%x boots next already, as %s", root, res.Entry)
	default:
		log.Printf("activated %x, which boots next as %s", root, res.Entry)
	}
	return &nodev1.ActivateImageResponse{Entry: res.Entry, AlreadyActive: res.AlreadyStaged, AlreadyInstalled: res.AlreadyInstalled}, nil
}

// DeactivateImage undoes ActivateImage. It moves the staged image's UKI back to its staged name, so
// the node boots the running image next. It takes the same lock as an upgrade and a rollback.
// Refusals are a failed precondition. An error reading or changing the ESP is internal.
func (s *Server) DeactivateImage(ctx context.Context, req *nodev1.DeactivateImageRequest) (*nodev1.DeactivateImageResponse, error) {
	root := req.RootHash
	if len(root) == 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the request names no image to deactivate")
	}
	unlock, err := s.lockSlots(ctx, "an image's deactivation")
	if err != nil {
		return nil, err
	}
	defer unlock()
	inactive, err := s.imageSlots().Deactivate(ctx, root)
	if err != nil {
		log.Printf("deactivation of %x failed: %v", root, err)
		return nil, fmt.Errorf("deactivate: %w", err)
	}
	if inactive {
		log.Printf("%x does not boot next already", root)
	} else {
		log.Printf("deactivated %x; the running image boots next", root)
	}
	return &nodev1.DeactivateImageResponse{AlreadyInactive: inactive}, nil
}

// checkStagedSlot returns an error if STATE has no config slot for the staged image with the root
// hash. Without config, the image would fail its health check and fall back, so it must not be
// activated.
func (s *Server) checkStagedSlot(rootHash []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepsStagedSlot(rootHash)
}

// keepsStagedSlot is checkStagedSlot for a caller that holds s.mu.
func (s *Server) keepsStagedSlot(rootHash []byte) error {
	if !s.keepsSlot(rootHash) {
		return fmt.Errorf("STATE holds no config for the image %x, which an upgrade stages with its config; it would boot without config", rootHash)
	}
	return nil
}
