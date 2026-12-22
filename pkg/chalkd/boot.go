package chalkd

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// bootStatus reads the state of the boot from the ESP. It reports:
//   - the booted entry and whether it was blessed
//   - the UKI an upgrade installed: staged, active, or failed when its tries are used up and
//     another image runs
//   - the image a rollback would boot, if STATE still has its config slot
//   - the image of the last rollback, while the node runs or stages it
//
// Each image has its root hash, its generation and the provenance from the record of installed
// images.
func (s *Server) bootStatus() *nodev1.BootStatus {
	st := &nodev1.BootStatus{}
	// A client that rebooted the node waits for the boot ID to change. Without an ID it can only
	// wait for the image.
	st.BootId = s.bootID()
	running, err := uki.RunningHash(s.Paths.Cmdline)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	images := s.images()
	st.Running = bootImage(images, running, 0)
	// A container only ever runs the image it was started from. It has no ESP, other slot or boot
	// counting.
	if s.Container {
		st.Blessed = true
		return st
	}
	entries, err := esp.Entries(s.Paths.ESP)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	booted, err := upgrade.Booted(entries, s.Paths.EFIVars, running)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Running.Generation = booted.Generation
	st.Entry, st.Blessed = booted.File, booted.TriesLeft < 0
	var failed esp.Entry
	for _, e := range entries {
		switch {
		// Ignore the UKIs of other images on the ESP, such as a rescue system.
		case e.ImageID != booted.ImageID, e.ID == booted.ID, bytes.Equal(e.RootHash, running):
		case e.Bad():
			failed = e
		}
	}
	// The staged entry is the one that boots next. It has a boot counter after an upgrade. It has
	// none after a rollback from a boot that was not found healthy. A rollback can also leave a
	// counted entry below the booted one, and that entry does not boot next.
	if e, ok := esp.StagedEntry(entries, booted.ImageID, booted); ok {
		st.Staged, st.StagedState = bootImage(images, e.RootHash, e.Generation), nodev1.SlotState_SLOT_STATE_ACTIVE
		// A delivery uses the same test to decide whether to skip the image's config slot. The
		// client can therefore predict what a delivery will do.
		st.StagedKnownGood = secondSlot{entry: e, booted: booted, active: true}.knownGood()
	} else if e, ok, err := esp.Staged(s.Paths.ESP, booted.ImageID); err != nil {
		st.Error = err.Error()
		return st
	} else if ok {
		// An image that is staged but not active yet has a staged file name. Its activation gives
		// the entry at least the generation in that name.
		st.Staged, st.StagedState = bootImage(images, e.RootHash, e.Generation), nodev1.SlotState_SLOT_STATE_STAGED
	}
	if failed.File != "" {
		st.Failed = bootImage(images, failed.RootHash, failed.Generation)
		st.Journal = s.failedBoot(failed)
	}
	// While another image boots next, a rollback is refused.
	if prev, ok := upgrade.Previous(entries, booted.ImageID, booted, running); ok && st.Staged == nil && s.keepsSlot(prev.RootHash) {
		st.Previous = bootImage(images, prev.RootHash, prev.Generation)
	}
	if to := s.rolledBackTo(); to != nil {
		switch {
		case bytes.Equal(to, running):
			st.Rollback = bootImage(images, to, st.Running.Generation)
		case st.Staged != nil && bytes.Equal(to, st.Staged.RootHash):
			st.Rollback = bootImage(images, to, st.Staged.Generation)
		}
	}
	return st
}

// images returns the node's record of the images it installed, with their provenance.
func (s *Server) images() upgrade.Images {
	return upgrade.ReadImages(filepath.Join(s.Paths.StateDir, upgrade.ImagesRecord))
}

// bootImage describes the image with the given root hash and generation, including its provenance.
func bootImage(images upgrade.Images, rootHash []byte, generation uint64) *nodev1.BootImage {
	p := images.Of(rootHash)
	return &nodev1.BootImage{RootHash: rootHash, Generation: generation, Revision: p.Revision, Tag: p.Tag}
}

// failedBoot returns what chalkd and the health check logged during the entry's last boot that was
// not found healthy. The check recorded it on VAR. It returns nil if there is no record for the
// entry's store and generation.
func (s *Server) failedBoot(e esp.Entry) []string {
	data, err := os.ReadFile(s.Paths.FailedBoot)
	if err != nil || len(e.RootHash) == 0 {
		return nil
	}
	recorded, lines, _ := strings.Cut(string(data), "\n")
	if recorded != recordHeader(e.RootHash, e.Generation) {
		return nil
	}
	return strings.Split(strings.TrimRight(lines, "\n"), "\n")
}

// recordHeader is the first line of a failed boot's record: the store's root hash and the entry's
// generation. It prevents the record from being shown for another image, or for a later
// installation of the same image.
func recordHeader(rootHash []byte, generation uint64) string {
	return "usrhash=" + hex.EncodeToString(rootHash) + " generation=" + strconv.FormatUint(generation, 10)
}
