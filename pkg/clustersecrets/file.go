package clustersecrets

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

var (
	// ErrLocked is returned by Open while another command has the secrets file locked.
	ErrLocked = errors.New("another command is changing the secrets file")
	// ErrChanged is returned by File.Replace if the file changed since it was read or last
	// replaced.
	ErrChanged = errors.New("the secrets file changed since it was read")
)

// File is a secrets file that a command changes in place. It keeps the file locked until Close. sum
// is the SHA-256 of the content when it was read or last replaced.
type File struct {
	path string
	lock *os.File
	sum  [sha256.Size]byte
}

// Open locks the secrets file at path and then reads it. The lock must come first, or a second
// command could read the state of a rotation while the first one advances it.
func Open(path string) (*File, []byte, error) {
	lock, err := lockFile(path)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("read the secrets file: %w", err)
	}
	return &File{path: path, lock: lock, sum: sha256.Sum256(data)}, data, nil
}

// OpenWait is like Open, but waits as w says while another command has the file locked.
func OpenWait(w Wait, path string) (*File, []byte, error) {
	lock, err := lockFileWait(w, path)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("read the secrets file: %w", err)
	}
	return &File{path: path, lock: lock, sum: sha256.Sum256(data)}, data, nil
}

// Close releases the file's lock. It does nothing on a nil File.
func (f *File) Close() error {
	if f == nil || f.lock == nil {
		return nil
	}
	err := f.lock.Close()
	f.lock = nil
	return err
}

// lockFile takes an exclusive lock on <file>.lock until the returned file is closed or the process
// ends. If path is a symbolic link, the lock file is next to the link's target. The lock file is
// never removed, because the next two commands could then lock different files.
func lockFile(path string) (*os.File, error) {
	name := path
	if real, err := filepath.EvalSymlinks(path); err == nil {
		name = real
	}
	name += ".lock"
	lock, err := atomicfile.Lock(name, 0o600, false)
	if errors.Is(err, atomicfile.ErrLocked) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("lock the secrets file: %w", err)
	}
	return lock, nil
}

// Replace replaces the file with data, like the package function Replace. It returns ErrChanged if
// the file changed since it was read or last replaced. The lock only keeps out other commands, and
// the change of an editor or a checkout would otherwise be lost.
func (f *File) Replace(data []byte) error { return f.replace(data, Replace) }

// Overwrite is like Replace but keeps the existing previous version, like the package function
// Overwrite.
func (f *File) Overwrite(data []byte) error { return f.replace(data, Overwrite) }

func (f *File) replace(data []byte, write func(string, []byte, fs.FileMode) error) error {
	current, err := os.ReadFile(f.path)
	if err != nil {
		return fmt.Errorf("read the secrets file again before replacing it: %w", err)
	}
	if sha256.Sum256(current) != f.sum {
		return ErrChanged
	}
	err = write(f.path, data, 0o600)
	if _, ok := errors.AsType[*UnsyncedError](err); err == nil || ok {
		f.sum = sha256.Sum256(data)
	}
	return err
}

// Create writes data with perm to a new file at path and syncs its directory. If only that sync
// fails, the error is an *UnsyncedError.
func Create(path string, data []byte, perm fs.FileMode) error {
	if err := atomicfile.WriteNew(path, data, perm); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return &UnsyncedError{path, err}
	}
	return nil
}

// Replace replaces path with data in one step and keeps the old content as PreviousOf(path).
//   - The data is written to a temporary file next to path and synced. path.prev becomes a link to
//     the current file, and the temporary file is renamed over path.
//   - path exists at all times. After a crash it has either the old or the new version.
//   - A new file is created with perm. An existing file keeps its mode.
//   - If path is a symbolic link, its target is replaced and the link stays.
//
// If the directory cannot be synced after the rename, the error is an *UnsyncedError.
func Replace(path string, data []byte, perm fs.FileMode) error {
	return replaceFile(path, data, perm, true)
}

// Overwrite is like Replace but does not change PreviousOf(path), which then stays an older version
// than the one replaced.
func Overwrite(path string, data []byte, perm fs.FileMode) error {
	return replaceFile(path, data, perm, false)
}

// replaceFile replaces path like Replace. It keeps the old content as PreviousOf(path) only if
// previous is set.
func replaceFile(path string, data []byte, perm fs.FileMode, previous bool) error {
	switch real, err := filepath.EvalSymlinks(path); {
	case err == nil:
		path = real
	case !errors.Is(err, fs.ErrNotExist):
		return err
	default:
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s is a link to a file that does not exist", path)
		}
	}
	info, err := os.Stat(path)
	exists := err == nil
	switch {
	case exists:
		perm = info.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	tmp, err := atomicfile.Stage(path, data, perm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer os.Remove(tmp)
	if exists && previous {
		if err := keepPrevious(path, perm); err != nil {
			return fmt.Errorf("keep the previous version of %s: %w", path, err)
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return &UnsyncedError{path, err}
	}
	return nil
}

// PreviousOf returns where Replace keeps the previous version of path. If path is a symbolic link,
// that is next to its target.
func PreviousOf(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return path + ".prev"
}

// keepPrevious replaces path.prev with the current content of path in one step. It uses a hard link
// if the file system supports it, otherwise a synced copy.
func keepPrevious(path string, perm fs.FileMode) error {
	next := path + ".prev.new"
	os.Remove(next)
	if err := os.Link(path, next); err != nil {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if err := atomicfile.WriteNew(next, data, perm); err != nil {
			return err
		}
	}
	return os.Rename(next, path+".prev")
}

// UnsyncedError means that a file was written but its directory could not be synced. A crash may
// still undo the write.
type UnsyncedError struct {
	Path string
	Err  error
}

func (e *UnsyncedError) Error() string {
	return fmt.Sprintf("%s is written, but its directory was not synced, so a crash may undo that: %v", e.Path, e.Err)
}

func (e *UnsyncedError) Unwrap() error { return e.Err }

// SyncDir syncs a directory after a rename into it. Tests here and in commands that write secrets
// files replace it with a function that fails.
var SyncDir = atomicfile.SyncDir
