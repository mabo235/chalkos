// Package atomicfile replaces files in one step, so a crash leaves the old content or the new,
// never part of either, and locks files against other processes.
package atomicfile

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// WriteFile replaces path with data and perm, creating its directory as MkdirAll does, and syncs
// the file and the directory, so the new content survives a crash once WriteFile returns. A failure after path was
// replaced is a ReplacedError.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	if err := Replace(path, data, perm); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return &ReplacedError{err}
	}
	return nil
}

// ReplacedError is the failure of a write after its target was replaced: readers find the new
// content, and Err is what failed after, such as the sync of the directory.
type ReplacedError struct{ Err error }

func (e *ReplacedError) Error() string { return e.Err.Error() }
func (e *ReplacedError) Unwrap() error { return e.Err }

// Replace replaces path with data and perm, creating its directory as MkdirAll does, and syncs the
// file but not the directory. It suits callers that write several files and sync their
// directories once.
func Replace(path string, data []byte, perm fs.FileMode) error {
	if err := MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := Stage(path, data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Stage writes data with perm to a synced temporary file in path's directory and returns its
// name, for the caller to rename over path or remove. On an error no temporary file is left.
func Stage(path string, data []byte, perm fs.FileMode) (name string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	err = f.Chmod(perm)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return f.Name(), nil
}

// WriteNew writes data with perm to a new file at path, which must not exist yet, and syncs it.
// A file it cannot write completely is removed again, so no partial file is left behind.
func WriteNew(path string, data []byte, perm fs.FileMode) error {
	return createNew(path, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// createNew creates a file that must not exist yet with what write writes, and removes it again
// when it cannot be written completely.
func createNew(path string, perm fs.FileMode, write func(w io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// MkdirAll creates dir with perm and the directories missing above it, as os.MkdirAll does, and
// syncs the parent of each directory it creates, so the new directories survive a crash once it
// returns. A directory that existed before the call is taken as durable and costs no sync; one
// another process creates meanwhile has its parent synced, since that process may not have yet.
// On an error MkdirAll removes the directories it created, so a retry creates and syncs them again.
func MkdirAll(dir string, perm fs.FileMode) error {
	return mkdirAll(dir, perm, SyncDir)
}

// mkdirAll is MkdirAll with sync syncing the parents.
func mkdirAll(dir string, perm fs.FileMode, sync func(dir string) error) error {
	var created []string
	err := mkdirMissing(dir, perm, sync, &created)
	if err != nil {
		for _, d := range slices.Backward(created) {
			os.Remove(d)
		}
	}
	return err
}

// mkdirMissing creates dir and the directories missing above it, adding each it creates to
// created.
func mkdirMissing(dir string, perm fs.FileMode, sync func(dir string) error, created *[]string) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return &fs.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
		}
		return nil
	}
	// Like os.MkdirAll, take the parent textually, without cleaning, so "x/../leaf" creates x. A
	// single name has / or the working directory as its parent.
	i := len(dir) - 1
	for i >= 0 && os.IsPathSeparator(dir[i]) {
		i--
	}
	for i >= 0 && !os.IsPathSeparator(dir[i]) {
		i--
	}
	parent := "."
	if i == 0 {
		parent = dir[:1]
	} else if i > 0 {
		parent = dir[:i]
		if err := mkdirMissing(parent, perm, sync, created); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, perm); err != nil {
		// Another process may have created it meanwhile, without having synced its parent yet.
		if info, serr := os.Lstat(dir); serr == nil && info.IsDir() {
			return sync(parent)
		}
		return err
	}
	*created = append(*created, dir)
	return sync(parent)
}

// SyncDir syncs a directory, so the names of the files renamed into it last survive a crash.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
