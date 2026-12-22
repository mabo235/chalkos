package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/imagepart"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// Previous returns the entry that a rollback boots. Among the image's UKIs with a generation below
// the booted entry's, it is the highest one that still has tries or is not counted, and that boots
// another store than the running one.
//
// An upgrade removes such a UKI before it writes the inactive slot, so the slot should still have
// its store. Rollback checks this anyway. Previous returns false if there is no such entry, for
// example after an install or a fallback, or if the booted entry's name has no generation.
func Previous(entries []esp.Entry, imageID string, booted esp.Entry, running []byte) (esp.Entry, bool) {
	top := esp.EntryGeneration(booted.ID, imageID)
	var prev esp.Entry
	var generation uint64
	for _, e := range entries {
		g := esp.EntryGeneration(e.ID, imageID)
		if g == 0 || g >= top || e.ImageID != imageID || e.Bad() || e.RootHash == nil || bytes.Equal(e.RootHash, running) {
			continue
		}
		if g > generation {
			prev, generation = e, g
		}
	}
	return prev, generation > 0
}

// Rollback makes the image from Previous, given by its root hash, the next boot again. The inactive
// slot must still have its store. Rollback checks the UKI like an upgrade checks a new one, and
// renames it to the image's next generation.
//
// The new name depends on whether the running image's boot was found healthy:
//
//   - If it was, the name has the UKI's tries. systemd-boot falls back to the running image if they
//     fail.
//   - If it was not, for example when leaving the upgrade that replaced the image, the name has no
//     tries. The image was found healthy before and boots with the config slot it last ran, so it
//     stays the known-good entry. If it were counted too, there might be only entries left that
//     were never found healthy.
//
// The rename is the only change, so a rollback that stops earlier has changed nothing. The caller
// must keep Install from running at the same time, because Install retires the slot.
//
// last is the root hash of the last rollback's image as recorded by the caller, or nil if there is
// none. If record is set, it is called once every check has passed, just before the rename, or if
// the image already boots next. An error from record stops the rollback.
//
// If the node runs the image, the result is AlreadyInstalled. If the image already boots next, from
// an entry without tries or because it is the image in last, the result is AlreadyStaged. Rollback
// refuses any other staged entry, even an upgrade's entry for the same image, because that upgrade
// replaced the previous image. A refusal is a RefusalError. Other errors are failures to read or
// change the disk or the ESP.
func (n *Node) Rollback(ctx context.Context, rootHash, last []byte, record func() error) (Result, error) {
	if record == nil {
		record = func() error { return nil }
	}
	running, err := uki.RunningHash(n.Cmdline)
	if err != nil {
		return Result{}, err
	}
	if bytes.Equal(rootHash, running) {
		return Result{AlreadyInstalled: true}, nil
	}
	imageID, all, booted, err := n.bootState(running)
	if err != nil {
		return Result{}, err
	}
	if staged, ok := esp.StagedEntry(all, imageID, booted); ok {
		switch {
		case bytes.Equal(staged.RootHash, rootHash) && (staged.TriesLeft < 0 || bytes.Equal(last, rootHash)):
			if err := record(); err != nil {
				return Result{}, err
			}
			return Result{AlreadyStaged: true, Entry: staged.File, Active: true}, nil
		// An upgrade always stages an entry with tries. An entry without tries has one of two
		// causes: a rollback from a boot that was not found healthy staged it, or it is a blessed
		// entry above the booted one, because an entry below it was picked in the boot menu.
		case staged.TriesLeft < 0:
			return Result{}, refused(fmt.Errorf("the image %x is staged to boot next from %s", staged.RootHash, staged.File))
		}
		return Result{}, refused(fmt.Errorf("the image %x is staged to boot next from %s; its upgrade replaced the image the node ran before", staged.RootHash, staged.File))
	}
	// An image that is staged but not yet active also replaced the previous image. The upgrade that
	// staged it removed the previous image's UKI and overwrote the slot.
	if staged, ok, err := esp.Staged(n.ESP, imageID); err != nil {
		return Result{}, err
	} else if ok {
		return Result{}, refused(fmt.Errorf("the image %x is staged in the inactive slot; its upgrade replaced the image the node ran before", staged.RootHash))
	}
	prev, ok := Previous(all, imageID, booted, running)
	switch {
	case !ok:
		return Result{}, refused(errors.New("the node keeps no image it ran before to roll back to"))
	case !bytes.Equal(prev.RootHash, rootHash):
		return Result{}, refused(fmt.Errorf("the image the node ran before is %x, not %x", prev.RootHash, rootHash))
	}
	// The renamed entry only boots before the others if their names order them by generation. The
	// same applies to an upgrade's new entry.
	if err := checkNames(all, imageID, booted, nil); err != nil {
		return Result{}, refused(err)
	}
	inactive, err := n.inactiveSlot(ctx, running)
	if err != nil {
		return Result{}, err
	}
	if !inactive.Holds(rootHash) {
		return Result{}, refused(fmt.Errorf("the inactive slot no longer holds the store of %x, which %s boots", rootHash, prev.File))
	}
	path := filepath.Join(n.ESP, esp.LinuxDir, prev.File)
	tries, err := n.checkKeptUKI(path, imageID, rootHash)
	if err != nil {
		return Result{}, err
	}
	generation, err := esp.NextGeneration(all, imageID)
	if err != nil {
		return Result{}, err
	}
	name := esp.CountedEntryName(imageID, generation, tries)
	if booted.TriesLeft >= 0 {
		name = esp.EntryName(imageID, generation)
	}
	if err := record(); err != nil {
		return Result{}, err
	}
	if err := esp.Name(n.ESP, path, name, n.Change); err != nil {
		return Result{}, err
	}
	log.Printf("%s %x boots next again as %s", imageID, rootHash, name)
	return Result{Entry: name, Active: true}, nil
}

// checkKeptUKI checks the UKI at path, which a rollback or an activation boots, with CheckUKI and
// returns the tries it asks for. It checks the signature again because db and dbx may have changed
// since the install. A refusal is a RefusalError; a failure to read the UKI or the firmware's
// variables is not.
func (n *Node) checkKeptUKI(path, imageID string, rootHash []byte) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	h := Header{ImageID: imageID, Platform: n.OSRelease["CHALKOS_PLATFORM"], Architecture: n.Architecture, Image: storeslot.Image{RootHash: rootHash}, UKI: imagepart.Part{Size: info.Size()}}
	return CheckUKI(f, h, n.EFIVars)
}

// KnownGood reports whether staged is the known-good image, staged by a rollback from a boot that
// was not found healthy. Its entry is not counted, while the booted entry is. The node falls back
// to it, with the config it last ran, until the boot is found healthy.
func KnownGood(staged, booted esp.Entry) bool {
	return staged.TriesLeft < 0 && booted.TriesLeft >= 0
}
