package atomicfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// TestLock refuses a second lock while the first is held, and takes it once that is released.
func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	f, err := Lock(path, 0o600, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path, 0o600, false); !errors.Is(err, ErrLocked) {
		t.Errorf("second Lock: err = %v, want ErrLocked", err)
	}
	f.Close()
	g, err := Lock(path, 0o600, true)
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	g.Close()
}

// An already cancelled context cannot take a free lock or create the file.
func TestLockContextCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if f, err := LockContext(ctx, path, 0o600); f != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v", f, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled call created lock file: %v", err)
	}
}

// A free lock is immediate. Even after a long wait the next retry is close.
func TestLockContextRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "lock")
		start := time.Now()
		holder, err := LockContext(t.Context(), path, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 0 {
			t.Fatal("uncontested lock waited")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		go func() {
			time.Sleep(time.Second)
			holder.Close()
		}()
		f, err := LockContext(ctx, path, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if elapsed := time.Since(start); elapsed < time.Second || elapsed > time.Second+50*time.Millisecond {
			t.Errorf("acquired after %s", elapsed)
		}
	})
}

// Race cancellation with acquisition. Either the caller owns the lock and
// closes it or LockContext closes it before returning the cancellation.
func TestLockContextCancelRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	for range 64 {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { cancel(); close(done) }()
		f, err := LockContext(ctx, path, 0o600)
		<-done
		if err == nil {
			if other, err := Lock(path, 0o600, false); !errors.Is(err, ErrLocked) {
				t.Fatalf("returned file does not hold lock: %v, %v", other, err)
			}
			f.Close()
		} else if f != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, %v", f, err)
		}
		next, err := Lock(path, 0o600, false)
		if err != nil {
			t.Fatalf("lock left behind: %v", err)
		}
		next.Close()
	}
}

// A cancelled waiter must release its resources even if the holder never leaves.
func TestLockContextTimeoutResources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	holder, err := Lock(path, 0o600, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	descriptors := func() int {
		dir := "/proc/self/fd"
		if runtime.GOOS != "linux" {
			dir = "/dev/fd"
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	beforeFD, beforeGo := descriptors(), runtime.NumGoroutine()
	for i := 1; i <= 256; i++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		f, err := LockContext(ctx, path, 0o600)
		cancel()
		if f != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attempt %d: got %v, %v", i, f, err)
		}
		// Check early too, so a regression cannot exhaust the process's threads.
		if i == 8 || i == 256 {
			fd, g := descriptors(), runtime.NumGoroutine()
			if fd > beforeFD+1 || g > beforeGo+1 {
				t.Fatalf("after %d timeouts with lock still held: descriptors %d -> %d, goroutines %d -> %d", i, beforeFD, fd, beforeGo, g)
			}
		}
	}
}
