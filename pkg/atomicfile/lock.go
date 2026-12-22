package atomicfile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("another process holds the lock")

// Lock opens or creates, with perm, the file at path, not following a symbolic link, and locks it
// exclusively until it is closed, so a crash leaves no lock behind. With wait unset it fails with
// ErrLocked while another process holds the lock.
func Lock(path string, perm fs.FileMode, wait bool) (*os.File, error) {
	f, err := openLock(path, perm)
	if err != nil {
		return nil, err
	}
	if err := Flock(f, wait); err != nil {
		f.Close()
		return nil, flockError(path, err)
	}
	return f, nil
}

// LockContext locks the file at path as Lock does with wait set, but gives up with ctx's error
// once ctx ends first. It retries a busy lock in the caller so no waiter outlives the call.
func LockContext(ctx context.Context, path string, perm fs.FileMode) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openLock(path, perm)
	if err != nil {
		return nil, err
	}
	if err := waitForLock(ctx, f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Try immediately, then back off to bound polling during long runs.
func waitForLock(ctx context.Context, f *os.File) error {
	for delay := time.Millisecond; ; delay = min(2*delay, 50*time.Millisecond) {
		switch err := Flock(f, false); err {
		case nil:
			// Cancellation can race with a successful acquisition.
			return ctx.Err()
		case ErrLocked:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		default:
			return flockError(f.Name(), err)
		}
	}
}

func openLock(path string, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, perm)
}

func flockError(path string, err error) error {
	if err == ErrLocked {
		return err
	}
	return &fs.PathError{Op: "flock", Path: path, Err: err}
}

// Flock takes an exclusive lock on the open file f; with wait unset it fails with ErrLocked.
func Flock(f *os.File, wait bool) error {
	how := unix.LOCK_EX
	if !wait {
		how |= unix.LOCK_NB
	}
	err := unix.Flock(int(f.Fd()), how)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}
