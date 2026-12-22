// Package upgrade installs a new image into the node's inactive store slot, where it is staged, and
// activates it, which makes it the next boot. systemd-boot counts the image's boots with the tries
// in the UKI's name until a boot is found healthy and blessed. If the tries are used up before
// that, it falls back to the running image.
//
// The steps are:
//
//   - Install retires the inactive slot, writes and checks the store and the UKI, and stages them.
//   - Activate renames the staged UKI so that it boots next.
//   - Upgrade runs both.
//   - Rollback makes the image from before an upgrade the next boot again, while the inactive slot
//     still has it.
//
// The node keeps no separate state. The slots' partition UUIDs and labels and the UKIs on the ESP
// show what is installed, staged and active. Each step can be stopped at any point and run again.
// At every point the disk boots the running image, or the new one with all its tries. The running
// slot and its UKI are never written.
//
// An image is identified by its store's root hash, and versions are never compared. Every UKI's
// os-release has the same image ID and an empty IMAGE_VERSION. systemd-boot therefore orders the
// entries of chalkos only by their IDs, the highest generation first.
//
// The installer also uses CheckUKI, CheckSecureBoot and storeslot.Writer.
// docs/how-it-works/node/upgrades.md describes the steps.
package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storeslot"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// Node is the running node that an upgrade changes.
type Node struct {
	Run tool.Runner
	// Ops opens and mounts the store that an upgrade checks.
	Ops hostops.Ops
	// Disk is the boot disk's device.
	Disk string
	// ESP is the mount point of the ESP, EFIVars that of efivarfs, and Cmdline the running kernel's
	// command line.
	ESP, EFIVars, Cmdline string
	// OSRelease is the running image's os-release.
	OSRelease map[string]string
	// Architecture is the node's architecture, spelled as in Header.
	Architecture string
	// OpenPartition opens a partition of the boot disk.
	OpenPartition func(p gpt.Partition, write bool) (storeslot.PartitionFile, error)
	// TableLock, if set, is held while the boot disk's partition table is read or changed. chalkd's
	// storage changes use the same lock.
	TableLock sync.Locker
	// LockWait is how long a read or change of the partition table waits for the disk's lock if
	// another program holds it. Zero means 30 seconds.
	LockWait time.Duration
	// Change, if set, is called before each change to the disk, the ESP or the firmware's
	// variables. If it returns an error, the upgrade stops there.
	Change func(what string) error
	// CheckStore, if set, checks the image before it becomes the next boot. Install mounts the
	// written store read-only through dm-verity at StoreMount and passes it to CheckStore, with a
	// context that the client cannot cancel.
	//
	// CheckStore returns a CheckError if it refuses the image. Any other error means that the check
	// failed to run. In both cases the slot stays retired and the running image stays the next
	// boot. The exception is an image that was already in the slot: it stays if its check failed to
	// run.
	CheckStore func(context.Context, Store) error
	StoreMount string
	// ESPSpace, if set, is used instead of reading the ESP's free space.
	ESPSpace func(dir string) (esp.Space, error)
	// CheckStaged, if set, checks the image that Activate is about to make the next boot. For
	// example, chalkd checks that STATE has the image's config. It is called once the staged image
	// is known to be the requested one, before the UKI and the slot are checked and before anything
	// changes. If it returns an error, the activation is refused.
	CheckStaged func(rootHash []byte) error
}

func (n *Node) change(what string) error {
	if n.Change == nil {
		return nil
	}
	return n.Change(what)
}

// Result describes what an upgrade did.
type Result struct {
	// AlreadyInstalled is set if the node already runs the image. Nothing was changed.
	AlreadyInstalled bool
	// AlreadyStaged is set if the inactive slot already had the image, staged or active. Its store
	// and UKI were not written again. Install checked the image again, unless it is the known-good
	// image. Activate changed nothing if the image was already active.
	AlreadyStaged bool
	// Entry is the file name of the image's UKI on the ESP. If the image is active, this is the
	// entry that boots it from the next boot on. Otherwise it is the staged name.
	Entry string
	// Active is set if the image boots next.
	Active bool
	// Wrote is set if the store was written. It is not set if the slot already had the store.
	Wrote bool
}

// StagedRetiredError is returned by an install whose image was already in the inactive slot, staged
// or active. The image was checked again, the check failed, and the image was retired. The slot no
// longer has an image. Err is the check's error.
type StagedRetiredError struct{ Err error }

func (e *StagedRetiredError) Error() string { return e.Err.Error() }

func (e *StagedRetiredError) Unwrap() error { return e.Err }

// CheckError means that CheckStore refused the image. It is not used for a failure to run the
// check, to mount the store, or to read the UKI that contains the path of the store's system. Err
// is the refusal.
type CheckError struct{ Err error }

func (e *CheckError) Error() string { return e.Err.Error() }

func (e *CheckError) Unwrap() error { return e.Err }

// RefusalError means that Install, Activate or Rollback refused the request. The reason may be the
// image, its header, a UKI, what is staged or boots next on the ESP, or a slot that is too small.
// It is not used for a failure to read or change the disk or the ESP, which has to be fixed on the
// node and not by the client. Err is the refusal.
type RefusalError struct{ Err error }

func (e *RefusalError) Error() string { return e.Err.Error() }

func (e *RefusalError) Unwrap() error { return e.Err }

// refused returns err as a RefusalError.
func refused(err error) error { return &RefusalError{Err: err} }

// StagedError is returned by Upgrade if Install staged the image but the activation failed. The
// image stays staged, as described by Result, which is Install's result. Err is the activation's
// error.
type StagedError struct {
	Result Result
	Err    error
}

func (e *StagedError) Error() string {
	return fmt.Sprintf("the image is staged as %s, but its activation failed: %v", e.Result.Entry, e.Err)
}

func (e *StagedError) Unwrap() error { return e.Err }

// Upgrade installs the image with Install and activates it with Activate, unless the node already
// runs it or it already boots next. If the activation fails, the image stays staged and the error
// is a StagedError.
func (n *Node) Upgrade(ctx context.Context, h Header, stream io.Reader) (Result, error) {
	res, err := n.Install(ctx, h, stream)
	if err != nil || res.AlreadyInstalled || res.Active {
		return res, err
	}
	a, err := n.Activate(ctx, h.RootHash)
	if err != nil {
		return Result{}, &StagedError{Result: res, Err: err}
	}
	res.Entry, res.Active = a.Entry, true
	return res, nil
}

// Install installs an image into the inactive slot and stages it there, so that Activate can make
// it the next boot. The stream contains the image's store, hash tree and UKI, in that order.
//
// Everything that can be checked without the received image is checked before the slot is retired.
// The slot stays retired until the received image has passed its checks too. If the slot already
// has the image, staged or active, the image is checked again and stays as it is.
//
// A refusal is a RefusalError, and a refusal by CheckStore is a CheckError. Other errors are
// failures to receive the image or to read or change the disk or the ESP.
func (n *Node) Install(ctx context.Context, h Header, stream io.Reader) (Result, error) {
	if err := h.Validate(); err != nil {
		return Result{}, refused(err)
	}
	if h.BootLoader.Size != 0 {
		return Result{}, refused(errors.New("an upgrade leaves the boot loader as it is; the image must not bring one"))
	}
	if h.Architecture != n.Architecture {
		return Result{}, refused(fmt.Errorf("the image is built for %s, this machine for %s", h.Architecture, n.Architecture))
	}
	running, err := uki.RunningHash(n.Cmdline)
	if err != nil {
		return Result{}, err
	}
	for _, field := range []struct{ name, image, node string }{
		{"image ID", h.ImageID, n.OSRelease["IMAGE_ID"]},
		{"platform", h.Platform, n.OSRelease["CHALKOS_PLATFORM"]},
	} {
		if field.node == "" {
			return Result{}, fmt.Errorf("the running image names no %s", field.name)
		}
		if field.image != field.node {
			return Result{}, refused(fmt.Errorf("the image's %s is %s, the node's %s", field.name, field.image, field.node))
		}
	}
	if bytes.Equal(h.RootHash, running) {
		return Result{AlreadyInstalled: true}, nil
	}
	inactive, err := n.inactiveSlot(ctx, running)
	if err != nil {
		return Result{}, err
	}
	all, err := esp.Entries(n.ESP)
	if err != nil {
		return Result{}, err
	}
	booted, err := Booted(all, n.EFIVars, running)
	if err != nil {
		return Result{}, err
	}
	// A name that was set by hand or corrupted may sort above the new entry. Examples are
	// chalkos_5a.efi, or chalkos_7+2147483648.efi, whose ID is the whole name.
	if err := checkNames(all, h.ImageID, booted, func(e esp.Entry) bool { return retired(e, h.ImageID, booted, running) }); err != nil {
		return Result{}, refused(err)
	}
	// Choose the generation before the retirement removes entries. Otherwise the new entry could
	// reuse the ID of an entry the node booted.
	generation, err := esp.NextStagedGeneration(n.ESP, all, h.ImageID)
	if err != nil {
		return Result{}, err
	}
	// The image already boots next, for example after an upgrade without a reboot. Check it again,
	// because this upgrade comes with a config for the image that replaces the one staged before.
	if staged, ok := esp.StagedEntry(all, h.ImageID, booted); ok && bytes.Equal(staged.RootHash, h.RootHash) && inactive.Holds(h.RootHash) {
		// The node's known-good image boots with the config it last ran. The caller refuses any
		// other config for it, so there is nothing to check or write again.
		if !KnownGood(staged, booted) {
			if err := n.recheck(ctx, h, inactive, staged, all, booted, running, true); err != nil {
				return Result{}, err
			}
		}
		return Result{AlreadyStaged: true, Entry: staged.File, Active: true}, nil
	}
	// The image is already staged, for example because an upgrade stopped before the activation. It
	// is also checked again, and stays staged.
	staged, ok, err := esp.Staged(n.ESP, h.ImageID)
	if err != nil {
		return Result{}, err
	}
	if ok && bytes.Equal(staged.RootHash, h.RootHash) && inactive.Holds(h.RootHash) {
		if err := n.recheck(ctx, h, inactive, staged, all, booted, running, false); err != nil {
			return Result{}, err
		}
		return Result{AlreadyStaged: true, Entry: staged.File}, nil
	}
	// Do not touch UKIs of other images on the ESP, such as a rescue system's. The os-release of a
	// UKI determines its image. If the UKI cannot be read, its file name does.
	entries := slices.DeleteFunc(slices.Clone(all), func(e esp.Entry) bool { return !ofImage(e, h.ImageID) })
	// Until the running image's boot is found healthy, the image it falls back to must stay.
	if booted.TriesLeft >= 0 {
		for _, e := range entries {
			// A UKI that cannot be read boots no image, so the node cannot fall back to it.
			if fallsBackTo(e, booted, running) {
				return Result{}, refused(fmt.Errorf("the boot of %s has not been found healthy yet; upgrade once it is, as the upgrade replaces %s, which the node falls back to", booted.File, e.File))
			}
		}
	}
	if err := inactive.Fits(h.Image); err != nil {
		return Result{}, refused(err)
	}
	if err := n.fitsESP(all, h, booted, running); err != nil {
		return Result{}, err
	}

	// The following steps change the disk. If the client goes away, sfdisk must not be killed while
	// it writes the partition table. The client's stream then ends, which stops the upgrade between
	// steps.
	ctx = context.WithoutCancel(ctx)
	if n.CheckStore != nil {
		// An earlier check that did not finish, for example because chalkd was stopped, may have
		// left its store open. This would keep the slot's partitions busy for the write.
		if err := n.releaseStore(ctx); err != nil {
			return Result{}, err
		}
	}
	if err := n.retire(ctx, all, h.ImageID, booted, running, inactive); err != nil {
		return Result{}, err
	}
	wrote, err := n.slots().Write(h.Image, inactive, stream)
	if err != nil {
		return Result{}, err
	}
	tmp, err := n.receiveUKI(h, stream)
	// A UKI under its temporary name is never booted, but it takes up space on the ESP that the
	// next upgrade needs. Once staged, the UKI has its staged name and this finds no file. If the
	// removal fails, the next retirement removes the file.
	defer func() {
		if tmp == "" {
			return
		}
		if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			log.Printf("remove %s: %v", tmp, rerr)
		}
	}()
	if err == nil && n.CheckStore != nil {
		_, err = n.checkStore(ctx, h, inactive, tmp)
	}
	var entry string
	if err == nil {
		entry, err = n.stage(ctx, h, inactive, tmp, generation)
	}
	if err != nil {
		return Result{}, err
	}
	log.Printf("installed %s %x into partitions %d and %d; it is staged as %s", h.ImageID, h.RootHash, inactive.Verity.Number, inactive.Data.Number, entry)
	return Result{Entry: entry, Wrote: wrote}, nil
}

// Activate makes the image staged in the inactive slot, given by its root hash, the next boot. It
// checks the staged UKI again like Install, because db and dbx may have changed, and renames it to
// <id>_<generation>+<tries>.efi. Install has already checked the config; CheckStaged may check
// more.
//
// The rename is the only change. If the activation fails, the UKI stays staged and the running
// image boots next. If the image already runs or already boots next, the result is AlreadyInstalled
// or AlreadyStaged.
//
// Activate refuses if no image is staged, or if another image is staged or boots next. A refusal is
// a RefusalError. Other errors are failures to read or change the disk or the ESP. The caller must
// keep Install and Rollback from running at the same time.
func (n *Node) Activate(ctx context.Context, rootHash []byte) (Result, error) {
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
	if active, ok := esp.StagedEntry(all, imageID, booted); ok {
		if bytes.Equal(active.RootHash, rootHash) {
			return Result{AlreadyStaged: true, Entry: active.File, Active: true}, nil
		}
		return Result{}, refused(fmt.Errorf("no image is staged: the image %x boots next from %s", active.RootHash, active.File))
	}
	staged, ok, err := esp.Staged(n.ESP, imageID)
	switch {
	case err != nil:
		return Result{}, err
	case !ok:
		return Result{}, refused(errors.New("no image is staged in the inactive slot"))
	case !bytes.Equal(staged.RootHash, rootHash):
		return Result{}, refused(fmt.Errorf("the image staged in the inactive slot is %x, not %x", staged.RootHash, rootHash))
	}
	if n.CheckStaged != nil {
		if err := n.CheckStaged(rootHash); err != nil {
			return Result{}, refused(err)
		}
	}
	// The new entry only boots before the others if their names order them by generation. Install
	// checked this before it staged the image, but an entry may have changed since.
	if err := checkNames(all, imageID, booted, nil); err != nil {
		return Result{}, refused(err)
	}
	inactive, err := n.inactiveSlot(ctx, running)
	if err != nil {
		return Result{}, err
	}
	if !inactive.Holds(rootHash) {
		return Result{}, refused(fmt.Errorf("the inactive slot no longer holds the store of %x, which %s boots", rootHash, staged.File))
	}
	path := filepath.Join(n.ESP, esp.LinuxDir, staged.File)
	tries, err := n.checkKeptUKI(path, imageID, rootHash)
	if err != nil {
		return Result{}, err
	}
	// When the image was staged, its generation was above that of every entry on the ESP. An entry
	// added since may have a higher one.
	next, err := esp.NextGeneration(all, imageID)
	if err != nil {
		return Result{}, refused(err)
	}
	name := esp.CountedEntryName(imageID, max(staged.Generation, next), tries)
	if err := esp.Name(n.ESP, path, name, n.Change); err != nil {
		return Result{}, err
	}
	log.Printf("activated %s %x; it boots next as %s", imageID, rootHash, name)
	return Result{Entry: name, Active: true}, nil
}

// Deactivate undoes Activate. It renames the image's entry that boots next back to its staged name,
// with the same generation, so that the running image boots next again. alreadyInactive is true if
// the image is staged but does not boot next.
//
// It refuses if no image is staged, or if another image is staged or boots next. The rename is the
// only change. The caller must keep Install, Activate and Rollback from running at the same time.
func (n *Node) Deactivate(ctx context.Context, rootHash []byte) (alreadyInactive bool, err error) {
	running, err := uki.RunningHash(n.Cmdline)
	if err != nil {
		return false, err
	}
	if bytes.Equal(rootHash, running) {
		return false, refused(fmt.Errorf("the node runs the image %x, which is not staged", rootHash))
	}
	imageID, all, booted, err := n.bootState(running)
	if err != nil {
		return false, err
	}
	if active, ok := esp.StagedEntry(all, imageID, booted); ok {
		if !bytes.Equal(active.RootHash, rootHash) {
			return false, refused(fmt.Errorf("the image %x boots next from %s, not %x", active.RootHash, active.File, rootHash))
		}
		name := esp.StagedName(imageID, active.Generation)
		if err := esp.Name(n.ESP, filepath.Join(n.ESP, esp.LinuxDir, active.File), name, n.Change); err != nil {
			return false, err
		}
		return false, nil
	}
	staged, ok, err := esp.Staged(n.ESP, imageID)
	switch {
	case err != nil:
		return false, err
	case !ok:
		return false, refused(errors.New("no image is staged in the inactive slot"))
	case !bytes.Equal(staged.RootHash, rootHash):
		return false, refused(fmt.Errorf("the image staged in the inactive slot is %x, not %x", staged.RootHash, rootHash))
	}
	return true, nil
}

// slots returns the slot writer for the node's boot disk.
func (n *Node) slots() *storeslot.Writer {
	return &storeslot.Writer{Run: n.Run, Disk: n.Disk, OpenPartition: n.OpenPartition, TableLock: n.TableLock, LockWait: n.LockWait, Change: n.Change}
}

// ofImage reports whether the UKI belongs to the image. This is the case if its os-release has the
// image's ID. If the file cannot be read as a UKI, its name must have a generation of the image. A
// UKI whose os-release has no IMAGE_ID belongs to another system, such as nixos, and systemd-boot
// sorts it by its ID.
func ofImage(e esp.Entry, imageID string) bool {
	if !e.Readable {
		_, ok, _ := esp.NameGeneration(e.ID, imageID)
		return ok
	}
	return e.ImageID == imageID
}

// retired reports whether the retirement removes the UKI. It removes the image's UKIs, except the
// one the node booted and those that boot the running store.
func retired(e esp.Entry, imageID string, booted esp.Entry, running []byte) bool {
	return ofImage(e, imageID) && e.ID != booted.ID && !bytes.Equal(e.RootHash, running)
}

// fallsBackTo reports whether the node can fall back to the entry e if the booted entry's tries are
// used up. This must be another readable entry that is not bad and boots another store than the
// running one.
func fallsBackTo(e, booted esp.Entry, running []byte) bool {
	return e.ID != booted.ID && !e.Bad() && e.RootHash != nil && !bytes.Equal(e.RootHash, running)
}

// bootState returns the running image's ID, the ESP's entries and the booted entry.
func (n *Node) bootState(running []byte) (imageID string, all []esp.Entry, booted esp.Entry, err error) {
	imageID = n.OSRelease["IMAGE_ID"]
	if imageID == "" {
		return "", nil, esp.Entry{}, errors.New("the running image names no image ID")
	}
	if all, err = esp.Entries(n.ESP); err != nil {
		return "", nil, esp.Entry{}, err
	}
	booted, err = Booted(all, n.EFIVars, running)
	return imageID, all, booted, err
}

// inactiveSlot returns the boot disk's slot that does not have the running store.
func (n *Node) inactiveSlot(ctx context.Context, running []byte) (storeslot.Slot, error) {
	parts, err := n.slots().ReadTable(ctx)
	if err != nil {
		return storeslot.Slot{}, err
	}
	_, inactive, err := slots(parts, running)
	return inactive, err
}

// checkNames refuses entries whose names chalkd would not have given them. A new entry only boots
// before the others if their names order them by generation. It checks the image's entries and the
// booted one, except those for which skip returns true.
func checkNames(all []esp.Entry, imageID string, booted esp.Entry, skip func(esp.Entry) bool) error {
	for _, e := range all {
		if skip != nil && skip(e) || !ofImage(e, imageID) && e.ID != booted.ID {
			continue
		}
		if err := misnamed(e, imageID); err != nil {
			return err
		}
	}
	return nil
}

// misnamed returns an error if chalkd would not have given the entry its name, because the next
// generation might then not boot before it. It is for entries that an upgrade or a rollback keeps
// on the ESP.
func misnamed(e esp.Entry, imageID string) error {
	if esp.EntryGeneration(e.ID, imageID) != 0 {
		return nil
	}
	return fmt.Errorf("%s on the ESP is not named %s_<generation>.efi with a generation from 1 on and no leading zeros, so the next generation might not boot before it; reinstall the node, or rename the entry", e.File, imageID)
}

// recheck checks the image in the inactive slot, staged or active, like an upgrade checks an image
// it has written. The result of a failed check depends on the failure:
//
//   - If CheckStore refuses the image, or the store cannot be mounted, the slot and the UKI are
//     retired. The error is a StagedRetiredError, which contains a CheckError if CheckStore refused
//     the image. If the retirement fails too, the image stays and the error says so.
//   - If CheckStore failed to run, for example because the image's checker did not finish, the
//     image stays and the next upgrade checks it again.
//   - If the image is active and the running image's boot has not been found healthy, the image is
//     not retired, because the node falls back to it.
func (n *Node) recheck(ctx context.Context, h Header, slot storeslot.Slot, staged esp.Entry, all []esp.Entry, booted esp.Entry, running []byte, active bool) error {
	if n.CheckStore == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if err := n.releaseStore(ctx); err != nil {
		return err
	}
	ran, err := n.checkStore(ctx, h, slot, filepath.Join(n.ESP, esp.LinuxDir, staged.File))
	if err == nil {
		return nil
	}
	if _, refused := errors.AsType[*CheckError](err); ran && !refused {
		return err
	}
	// Until the running image's boot is found healthy, the node may fall back to the active image.
	// It therefore stays.
	if active && booted.TriesLeft >= 0 {
		return err
	}
	if rerr := n.retire(ctx, all, h.ImageID, booted, running, slot); rerr != nil {
		where := "which is still staged"
		if active {
			where = "which still boots next"
		}
		return errors.Join(err, fmt.Errorf("retire the image in the inactive slot, %s: %w", where, rerr))
	}
	return &StagedRetiredError{Err: err}
}

// retiring lists the files on the ESP that the retirement removes. It includes every file with a
// staged name, even one that is not a UKI of the image, because the slot it would boot is retired.
func (n *Node) retiring(entries []esp.Entry, imageID string, booted esp.Entry, running []byte) ([]string, error) {
	remove, err := esp.Unnamed(n.ESP, "")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if retired(e, imageID, booted, running) {
			remove = append(remove, e.File)
		}
	}
	return remove, nil
}

// fitsESP refuses an image whose UKI does not fit on the ESP even after the retirement has removed
// its files. It is called before the retirement, which removes the image that the node could roll
// back to. A node's ESP keeps the size from its install, and a later image's UKI may be too large
// for it.
func (n *Node) fitsESP(entries []esp.Entry, h Header, booted esp.Entry, running []byte) error {
	remove, err := n.retiring(entries, h.ImageID, booted, running)
	if err != nil {
		return err
	}
	spaceOf := n.ESPSpace
	if spaceOf == nil {
		spaceOf = esp.SpaceOf
	}
	space, err := spaceOf(n.ESP)
	if err != nil {
		return err
	}
	if err := esp.Fits(n.ESP, space, h.UKI.Size, remove); err != nil {
		return refused(err)
	}
	return nil
}

// retire removes the image's UKIs except those that boot the running store. It also removes the
// staged UKI and any that an upgrade left half written. It then changes the inactive slot so that
// nothing finds it.
func (n *Node) retire(ctx context.Context, entries []esp.Entry, imageID string, booted esp.Entry, running []byte, slot storeslot.Slot) error {
	remove, err := n.retiring(entries, imageID, booted, running)
	if err != nil {
		return err
	}
	if err := esp.Remove(n.ESP, remove, n.Change); err != nil {
		return err
	}
	return n.slots().Retire(ctx, slot)
}

// receiveUKI writes the UKI to the ESP under a name that systemd-boot ignores, and checks it. It
// returns the file's path, even with an error if the file may exist.
func (n *Node) receiveUKI(h Header, stream io.Reader) (string, error) {
	if err := n.change("write the UKI"); err != nil {
		return "", err
	}
	tmp, err := esp.Temporary(n.ESP, h.RootHash)
	if err != nil {
		return "", err
	}
	if _, err := ReceiveUKI(tmp, h, stream, n.EFIVars); err != nil {
		return tmp, err
	}
	if err := ExpectEnd(stream, "UKI"); err != nil {
		return tmp, err
	}
	return tmp, nil
}

// ExpectEnd checks that the stream ends after its last part. last is that part's name for errors.
// It refuses a stream with more data. It also fails if reading the end fails, for example in a pull
// whose last layer is longer than the header says.
func ExpectEnd(stream io.Reader, last string) error {
	extra, err := io.Copy(io.Discard, io.LimitReader(stream, 1))
	if err != nil {
		return fmt.Errorf("receive the %s: %w", last, err)
	}
	if extra > 0 {
		return refused(fmt.Errorf("the stream goes on after the %s", last))
	}
	return nil
}

// stage gives the slot the partition UUIDs and labels by which systemd finds the image, and gives
// the UKI its staged name. systemd-boot ignores that name, so nothing boots the slot until Activate
// renames the UKI.
func (n *Node) stage(ctx context.Context, h Header, slot storeslot.Slot, tmp string, generation uint64) (string, error) {
	if err := n.slots().Activate(ctx, slot, h.Image); err != nil {
		return "", err
	}
	name := esp.StagedName(h.ImageID, generation)
	if err := esp.Name(n.ESP, tmp, name, n.Change); err != nil {
		return "", err
	}
	return name, nil
}

// slots finds the boot disk's two store slots by pairing verity and data partitions in disk order.
// booted is the slot with the running image and inactive is the other one.
func slots(parts []gpt.Partition, running []byte) (booted, inactive storeslot.Slot, err error) {
	pairs, err := storeslot.StoreSlots("the boot disk", parts)
	if err != nil {
		return storeslot.Slot{}, storeslot.Slot{}, err
	}
	dataUUID, verityUUID := storeslot.PartitionUUIDs(running)
	for i, s := range pairs {
		if !s.Holds(running) {
			continue
		}
		other := pairs[1-i]
		for _, uuid := range []string{other.Data.UUID, other.Verity.UUID} {
			if uuid == dataUUID || uuid == verityUUID {
				return storeslot.Slot{}, storeslot.Slot{}, fmt.Errorf("the inactive slot carries the running store's partition UUID %s; which partition the node runs is unknown", uuid)
			}
		}
		return s, other, nil
	}
	return storeslot.Slot{}, storeslot.Slot{}, errors.New("no slot of the boot disk holds the running image's store")
}
