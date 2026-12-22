package esp

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// tempPrefix starts the temporary name under which a UKI is written. systemd-boot ignores files
// whose names start with a dot.
const tempPrefix = ".chalkos-"

// Temporary returns the path to which a UKI is written before it gets its final name, in the ESP
// mounted at dir. rootHash is that of the store it boots. Temporary also creates the directory.
func Temporary(dir string, rootHash []byte) (string, error) {
	linux := filepath.Join(dir, LinuxDir)
	if err := os.MkdirAll(linux, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(linux, tempPrefix+hex.EncodeToString(rootHash)+".efi"), nil
}

// stagedPrefix starts the name of the UKI of an image that is staged in the inactive slot until it
// is activated. systemd-boot ignores it like a temporary UKI. The image stays staged when chalkd or
// the node restarts.
const stagedPrefix = ".staged-"

// StagedName returns .staged-<id>_<generation>.efi, the name in /EFI/Linux of the UKI of an image
// staged in the inactive slot. The generation is chosen at staging, before the retirement removes
// entries with higher ones. The activated entry gets at least this generation, so it never reuses
// the ID of an entry that the node has booted.
func StagedName(imageID string, generation uint64) string {
	return stagedPrefix + EntryName(imageID, generation)
}

// Staged reads the UKI of the staged image from the ESP mounted at dir. The entry has the
// generation from the StagedName, but no ID and no tries counter. The result is false if there is
// no such UKI.
//
// A file with the staged prefix is ignored if its name has no generation of the image or if it is
// not a UKI of the image. The next upgrade's retirement removes it. There is normally only one
// staged UKI, because a retirement removes them. If there are two, the higher generation counts.
func Staged(dir, imageID string) (Entry, bool, error) {
	names, err := StagedFiles(dir)
	if err != nil {
		return Entry{}, false, err
	}
	var staged Entry
	for _, name := range names {
		g := EntryGeneration(strings.ToLower(strings.TrimPrefix(name, stagedPrefix)), imageID)
		if g == 0 || g < staged.Generation {
			continue
		}
		img, readable, err := readUKI(filepath.Join(dir, LinuxDir, name), os.Open)
		if err != nil {
			return Entry{}, false, fmt.Errorf("read %s on the ESP: %w", name, err)
		}
		root, herr := img.UsrHash()
		if !readable || img.ID() != imageID || herr != nil {
			continue
		}
		staged = Entry{File: name, TriesLeft: -1, TriesDone: -1, Readable: true, ImageID: imageID, RootHash: root, Generation: g}
	}
	return staged, staged.File != "", nil
}

// StagedFiles lists the files with the name of a staged UKI in the ESP mounted at dir. They can be
// of any image and need not be UKIs.
func StagedFiles(dir string) ([]string, error) {
	files, err := os.ReadDir(filepath.Join(dir, LinuxDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the UKIs on the ESP: %w", err)
	}
	var staged []string
	for _, f := range files {
		if strings.HasPrefix(f.Name(), stagedPrefix) && !f.IsDir() {
			staged = append(staged, f.Name())
		}
	}
	return staged, nil
}

// NextStagedGeneration is like NextGeneration, but also counts the image's staged names on the ESP
// at dir, whatever the files contain. A retirement removes a staged UKI together with higher
// entries, such as that of a failed upgrade. Without this, the next staged image would reuse the
// generation of such an entry.
func NextStagedGeneration(dir string, entries []Entry, imageID string) (uint64, error) {
	names, err := StagedFiles(dir)
	if err != nil {
		return 0, err
	}
	all := slices.Clone(entries)
	for _, name := range names {
		all = append(all, Entry{File: name, ID: strings.ToLower(strings.TrimPrefix(name, stagedPrefix))})
	}
	return NextGeneration(all, imageID)
}

// Unnamed lists the files with a Temporary name or a StagedName, of any image, in the ESP mounted
// at dir. The file at the path keep is left out. The files are UKIs that an install or upgrade
// wrote but never renamed, and the UKI of an image staged in the inactive slot.
func Unnamed(dir, keep string) ([]string, error) {
	files, err := os.ReadDir(filepath.Join(dir, LinuxDir))
	if err != nil {
		return nil, fmt.Errorf("list the UKIs on the ESP: %w", err)
	}
	var left []string
	for _, f := range files {
		if (strings.HasPrefix(f.Name(), tempPrefix) || strings.HasPrefix(f.Name(), stagedPrefix)) && f.Name() != filepath.Base(keep) {
			left = append(left, f.Name())
		}
	}
	return left, nil
}

// Remove removes the given UKIs from the ESP mounted at dir and then syncs the ESP. If change is
// set, it is called before each removal.
func Remove(dir string, files []string, change func(what string) error) error {
	for _, name := range files {
		if err := call(change, "remove "+name); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, LinuxDir, name)); err != nil {
			return fmt.Errorf("remove %s from the ESP: %w", name, err)
		}
	}
	if len(files) == 0 {
		return nil
	}
	return Sync(dir)
}

// Name renames the UKI at the path from, which has a Temporary name or a StagedName, to name in the
// ESP mounted at dir and syncs the ESP. If change is set, it is called first.
func Name(dir, from, name string, change func(what string) error) error {
	if err := call(change, "name the UKI "+name); err != nil {
		return err
	}
	if err := os.Rename(from, filepath.Join(dir, LinuxDir, name)); err != nil {
		return fmt.Errorf("name the UKI %s: %w", name, err)
	}
	return Sync(dir)
}

// Sync flushes the ESP mounted at dir, starting with the directory of its UKIs. The boot loader
// reads the ESP without the kernel's caches.
func Sync(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	linux, err := os.Open(filepath.Join(dir, LinuxDir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		err := linux.Sync()
		linux.Close()
		if err != nil {
			return fmt.Errorf("sync the ESP: %w", err)
		}
	}
	if err := unix.Syncfs(int(d.Fd())); err != nil {
		return fmt.Errorf("sync the ESP: %w", err)
	}
	return nil
}

func call(change func(string) error, what string) error {
	if change == nil {
		return nil
	}
	return change(what)
}

// Space is the free space of a file system in bytes, with its block size.
type Space struct{ Free, Block int64 }

// SpaceOf returns the free space of the file system that contains dir.
func SpaceOf(dir string) (Space, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Space{}, fmt.Errorf("read the free space of the ESP: %w", err)
	}
	return Space{Free: int64(st.Bavail) * st.Bsize, Block: st.Bsize}, nil
}

// Fits returns an error if a UKI of size bytes does not fit on the ESP mounted at dir after the
// UKIs in remove are removed. space is its free space now. Files take up whole blocks.
func Fits(dir string, space Space, size int64, remove []string) error {
	blocks := func(n int64) int64 {
		if space.Block <= 0 {
			return n
		}
		return (n + space.Block - 1) / space.Block * space.Block
	}
	free := space.Free
	for _, name := range remove {
		fi, err := os.Stat(filepath.Join(dir, LinuxDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		free += blocks(fi.Size())
	}
	if free < blocks(size) {
		return fmt.Errorf("the ESP has %d bytes free, and the UKI of %d bytes needs more", free, size)
	}
	return nil
}
