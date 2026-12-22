// Package esp reads and writes the UKIs on an ESP, in /EFI/Linux where systemd-boot looks for them.
// It lists them with the image and generation that each boots. A new UKI is first written under a
// name that systemd-boot ignores and then renamed. The UKI of an image staged in the inactive slot
// keeps such a name until the image is activated.
package esp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// LinuxDir is the directory on the ESP in which systemd-boot looks for UKIs.
const LinuxDir = "EFI/Linux"

// Entry is a UKI on the ESP, as systemd-boot sees it.
type Entry struct {
	// File is the name in /EFI/Linux. ID is the boot loader entry's ID, which is the name in lower
	// case without the tries counter.
	File, ID string
	// TriesLeft and TriesDone are the tries counter in the name. They are -1 without a counter,
	// which means that the entry's boot was found good or was never counted.
	TriesLeft, TriesDone int
	// Readable is set if the file can be parsed as a UKI. ImageID is the image ID in its
	// os-release, and RootHash is the root hash of the store it boots. Both are empty if the file
	// cannot be parsed.
	Readable bool
	ImageID  string
	RootHash []byte
	// Generation is the generation in the name <image ID>_<generation>.efi. It is 0 if the name has
	// none or the UKI cannot be read.
	Generation uint64
}

// Bad reports whether systemd-boot has used up the entry's tries.
func (e Entry) Bad() bool { return e.TriesLeft == 0 }

// NameGeneration parses the generation in an entry ID of the image. The ID is the image ID, an
// underscore and a decimal number, in lower case. Only the name counts, because systemd-boot orders
// entries by name, whatever the UKI contains. ok is false for an ID of another form. err is set if
// the number does not fit a uint64.
func NameGeneration(id, imageID string) (g uint64, ok bool, err error) {
	s, found := strings.CutPrefix(id, strings.ToLower(imageID)+"_")
	if !found {
		return 0, false, nil
	}
	if s, found = strings.CutSuffix(s, ".efi"); !found || s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false, nil
	}
	g, err = strconv.ParseUint(s, 10, 64)
	return g, true, err
}

// EntryGeneration returns the generation in an entry ID, but only if the ID has the form that
// chalkos writes: a number from 1 without leading zeros. Otherwise it returns 0. No two names then
// have the same generation, and generations sort like the names do in systemd-boot.
func EntryGeneration(id, imageID string) uint64 {
	g, ok, err := NameGeneration(id, imageID)
	if !ok || err != nil || g < 1 || id != strings.ToLower(EntryName(imageID, g)) {
		return 0
	}
	return g
}

// NextGeneration returns the generation for an upgrade's new entry. It is one above the highest in
// any of the image's names on the ESP, even if that UKI cannot be read or is of another image.
// systemd-boot only compares the IDs of chalkos's entries and boots the highest first, so the new
// entry boots next. NextGeneration fails if a generation does not fit a uint64 or the highest is
// the maximum.
func NextGeneration(entries []Entry, imageID string) (uint64, error) {
	var highest uint64
	for _, e := range entries {
		g, ok, err := NameGeneration(e.ID, imageID)
		if !ok {
			continue
		}
		if err != nil || g == math.MaxUint64 {
			return 0, fmt.Errorf("%s on the ESP names a generation too large for another to follow; remove it, or reinstall the node", e.File)
		}
		highest = max(highest, g)
	}
	return highest + 1, nil
}

// StagedEntry returns the entry of the image that boots next, if that is not the booted one. This
// is the entry with the highest generation in its name, if its UKI is of the image and it has tries
// left. After an upgrade it has a tries counter. After a rollback from a boot that was not found
// healthy it has none.
//
// The result is false if the running image boots next. That is the case if the highest entry is the
// booted one, is bad, or boots the same store as the booted one. The last can happen if a lower
// entry was picked in the boot menu.
func StagedEntry(entries []Entry, imageID string, booted Entry) (Entry, bool) {
	var highest Entry
	var generation uint64
	tied := false
	for _, e := range entries {
		g, ok, err := NameGeneration(e.ID, imageID)
		switch {
		case !ok:
		case err != nil:
			// A number that does not fit a uint64 is higher than any other.
			return Entry{}, false
		case g > generation:
			highest, generation, tied = e, g, false
		case g == generation:
			tied = true
		}
	}
	// If two names have the highest generation, such as chalkos_06+3.efi and chalkos_6+3.efi,
	// systemd-boot's order does not say which boots next.
	if generation == 0 || tied || highest.ImageID != imageID || highest.ID == booted.ID || highest.Bad() || highest.RootHash != nil && bytes.Equal(highest.RootHash, booted.RootHash) {
		return Entry{}, false
	}
	return highest, true
}

// EntryName returns the file name of the image's UKI without a tries counter, as an install writes
// it.
func EntryName(imageID string, generation uint64) string {
	return fmt.Sprintf("%s_%d.efi", imageID, generation)
}

// CountedEntryName returns the file name of the image's UKI with a tries counter, as an upgrade
// writes it.
func CountedEntryName(imageID string, generation uint64, tries int) string {
	return fmt.Sprintf("%s_%d+%d.efi", imageID, generation, tries)
}

// Counted reports whether a UKI's file name has a tries counter, such as chalkos_3+3.efi.
// systemd-boot then counts the boots of its entry.
func Counted(file string) bool {
	_, left, _ := parseEntryName(file)
	return left >= 0
}

// parseEntryName splits a UKI's file name into the entry's ID and its tries counter, like
// systemd-boot. The counter is between the last "+" and the suffix. A malformed counter, or one
// with a number that does not fit an int32, is ignored, because systemd-boot rejects it.
func parseEntryName(file string) (id string, left, done int) {
	const suffix = ".efi"
	plus := strings.LastIndexByte(file, '+')
	if plus < 0 {
		return strings.ToLower(file), -1, -1
	}
	counter := file[plus+1:]
	end := len(counter) - len(suffix)
	if end < 1 || !strings.EqualFold(counter[end:], suffix) {
		return strings.ToLower(file), -1, -1
	}
	l, d, hasDone := strings.Cut(counter[:end], "-")
	left, err := strconv.Atoi(l)
	if err != nil || left < 0 || left > math.MaxInt32 || strings.ContainsAny(l, "+-") {
		return strings.ToLower(file), -1, -1
	}
	done = 0
	if hasDone {
		if done, err = strconv.Atoi(d); err != nil || done < 0 || done > math.MaxInt32 || strings.ContainsAny(d, "+-") {
			return strings.ToLower(file), -1, -1
		}
	}
	return strings.ToLower(file[:plus] + suffix), left, done
}

// Entries lists the UKIs on the ESP mounted at esp, in name order, without the files that
// systemd-boot ignores.
func Entries(esp string) ([]Entry, error) {
	return entries(esp, os.Open)
}

// entries lists the UKIs and opens each with open. If a UKI disappears between listing and reading,
// it lists them again. This happens when systemd-bless-boot renames the booted UKI after its boot
// was found healthy.
func entries(esp string, open func(string) (*os.File, error)) ([]Entry, error) {
	list, err := listEntries(esp, open)
	if errors.Is(err, fs.ErrNotExist) {
		list, err = listEntries(esp, open)
	}
	return list, err
}

func listEntries(esp string, open func(string) (*os.File, error)) ([]Entry, error) {
	dir := filepath.Join(esp, LinuxDir)
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the UKIs on the ESP: %w", err)
	}
	var entries []Entry
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".efi") || strings.HasPrefix(strings.ToLower(name), "auto-") {
			continue
		}
		e := Entry{File: name}
		e.ID, e.TriesLeft, e.TriesDone = parseEntryName(name)
		img, readable, err := readUKI(filepath.Join(dir, name), open)
		if err != nil {
			return nil, fmt.Errorf("read %s on the ESP: %w", name, err)
		}
		if readable {
			e.Readable = true
			e.ImageID = img.ID()
			e.RootHash, _ = img.UsrHash()
			e.Generation = EntryGeneration(e.ID, e.ImageID)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// readUKI reads the UKI at path. readable is false for a file that can be read but is not a UKI. If
// the file cannot be opened or read, readUKI returns an error instead. The difference matters
// because an upgrade removes the image's UKIs that are not readable, and a UKI that the ESP failed
// to deliver may boot the running store.
func readUKI(path string, open func(string) (*os.File, error)) (_ uki.Image, readable bool, _ error) {
	f, err := open(path)
	if err != nil {
		return uki.Image{}, false, err
	}
	defer f.Close()
	r := &recordingReader{r: f}
	img, err := uki.Read(r)
	if r.err != nil {
		return uki.Image{}, false, r.err
	}
	return img, err == nil, nil
}

// recordingReader keeps the first read error other than the end of the file. uki.Read would report
// such an error as a file that is not a UKI.
type recordingReader struct {
	r   io.ReaderAt
	err error
}

func (r *recordingReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.r.ReadAt(p, off)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
