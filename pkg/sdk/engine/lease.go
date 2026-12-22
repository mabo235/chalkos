package engine

import "time"

// Lease is an executor's right to change a cluster. A run checks it before every side effect and
// sends nothing more once it has lapsed.
type Lease interface {
	// Check returns an error once the lease has lapsed at now. now is wall clock time without the
	// monotonic reading, so that a machine that was suspended finds its lease lapsed when it wakes.
	Check(now time.Time) error
}

// FileLease is the lease of a FileStore's run lock. The process holds the lock as long as it lives,
// so this lease never lapses. The nodes' fences stop runs from other machines.
type FileLease struct{}

func (FileLease) Check(time.Time) error { return nil }
