// Package atomicfile replaces files in one step and locks files against other processes. After a
// crash, a replaced file has either its old or its new content, never a part of either.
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

// WriteFile replaces path with data and perm. It creates a missing directory with MkdirAll. It
// syncs the file and the directory, so the new content survives a crash once WriteFile returns. A
// failure after path was replaced is a ReplacedError.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	if err := Replace(path, data, perm); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return &ReplacedError{err}
	}
	return nil
}

// ReplacedError is a write that failed after its target was replaced. Readers already see the new
// content. Err is the later failure, such as syncing the directory.
type ReplacedError struct{ Err error }

func (e *ReplacedError) Error() string { return e.Err.Error() }
func (e *ReplacedError) Unwrap() error { return e.Err }

// Replace replaces path with data and perm, and creates a missing directory with MkdirAll. It syncs
// the file but not the directory, for callers that write several files and then sync each directory
// once.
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

// Stage writes data with perm to a temporary file in path's directory, syncs it and returns its
// name. The caller renames it over path or removes it. After an error, no temporary file remains.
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

// WriteNew writes data with perm to a new file at path and syncs it. path must not exist yet. If
// the write fails, WriteNew removes the partial file.
func WriteNew(path string, data []byte, perm fs.FileMode) error {
	return createNew(path, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// createNew creates a file at path, which must not exist yet, and fills it with write. If that
// fails, it removes the partial file.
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

// MkdirAll creates dir and its missing parents with perm, like os.MkdirAll. It also syncs the
// parent of each directory it creates, so the new directories survive a crash once it returns.
//
// A directory that existed before the call is assumed to be durable and is not synced. If another
// process creates one of the directories during the call, its parent is synced too, because that
// process may not have done so yet. On an error MkdirAll removes the directories it created, so
// that a retry creates and syncs them again.
func MkdirAll(dir string, perm fs.FileMode) error {
	return mkdirAll(dir, perm, SyncDir)
}

// mkdirAll is MkdirAll with a replaceable sync function.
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

// mkdirMissing creates dir and its missing parents, and appends each directory it creates to
// created.
func mkdirMissing(dir string, perm fs.FileMode, sync func(dir string) error, created *[]string) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return &fs.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
		}
		return nil
	}
	// Like os.MkdirAll, split off the parent without cleaning the path, so that "x/../leaf" creates
	// x. The parent of a single name is / or the working directory.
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
		// Another process may have created the directory meanwhile and not synced its parent yet.
		if info, serr := os.Lstat(dir); serr == nil && info.IsDir() {
			return sync(parent)
		}
		return err
	}
	*created = append(*created, dir)
	return sync(parent)
}

// SyncDir syncs a directory, so that files created in it or renamed into it survive a crash.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
