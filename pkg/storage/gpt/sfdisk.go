package gpt

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// DefaultLockWait is how long Sfdisk waits for a disk's lock if LockWait is zero.
const DefaultLockWait = 30 * time.Second

// lockRetry is the time between attempts to lock a disk that another program has locked.
const lockRetry = 250 * time.Millisecond

// Sfdisk runs sfdisk on one disk. sfdisk takes the disk's BSD lock before it reads or writes
// anything. systemd-repart takes the same lock, and udev waits for it before it probes the disk.
//
// While another program has the lock, sfdisk is run again until LockWait has passed. It must not
// wait without a limit, because its callers have locks that other requests wait for, such as
// chalkd's.
type Sfdisk struct {
	Run tool.Runner
	// Disk is the disk's device.
	Disk string
	// LockWait is how long a run waits for the disk's lock. Zero means DefaultLockWait.
	LockWait time.Duration
}

// Exec runs sfdisk with the arguments, which must include the disk where sfdisk expects it.
func (s Sfdisk) Exec(ctx context.Context, args ...string) ([]byte, error) {
	wait := s.LockWait
	if wait == 0 {
		wait = DefaultLockWait
	}
	var out []byte
	// LockWait limits only the retries. An sfdisk that is writing the table is not killed.
	err := poll.Until(ctx, "", wait, lockRetry, func(context.Context) error {
		var err error
		out, err = tool.Run(ctx, s.Run, "sfdisk", append([]string{"--lock=nonblock"}, args...)...)
		if err != nil && !locked(err) {
			return poll.Permanent{Err: err}
		}
		return err
	})
	switch {
	case err == nil || !locked(err):
		return out, err
	case ctx.Err() != nil:
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("another program kept %s locked for %v: %w", s.Disk, wait, err)
}

// locked reports whether sfdisk failed because another program has locked the disk.
func locked(err error) bool {
	return strings.Contains(err.Error(), "already locked")
}

// ReadTable reads the disk's GPT.
func (s Sfdisk) ReadTable(ctx context.Context) ([]Partition, error) {
	out, err := s.Exec(ctx, "--json", s.Disk)
	if err != nil {
		return nil, fmt.Errorf("read the partition table of %s: %w", s.Disk, err)
	}
	return ParseTable(s.Disk, out)
}
