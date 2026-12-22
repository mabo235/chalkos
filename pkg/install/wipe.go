package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
)

// Disk is a disk opened for wiping.
type Disk interface {
	io.WriterAt
	Sync() error
	// RereadPartitions makes the kernel forget the disk's old partitions.
	RereadPartitions() error
	Close() error
}

// blockDevice is a whole disk, opened exclusively. The kernel refuses to open it while one of its
// partitions is mounted or used by a device mapper or RAID device.
type blockDevice struct{ *os.File }

// lockRetry is the delay before openExclusive tries again to lock a disk that another process has
// locked.
const lockRetry = 100 * time.Millisecond

// diskLockWait is how long openExclusive waits for a disk that another process has locked, the same
// as for sfdisk. The install has chalkd's lock during this time.
var diskLockWait = gpt.DefaultLockWait

func openExclusive(ctx context.Context, path string) (Disk, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_EXCL, 0)
	if err != nil {
		return nil, err
	}
	// When a disk is closed after writing, udev probes it and rereads its partition table. The lock
	// makes udev wait until the kernel has dropped the old partitions, so there is no race between
	// the two.
	err = poll.Until(ctx, "", diskLockWait, lockRetry, func(context.Context) error {
		err := atomicfile.Flock(f, false)
		if err != nil && !errors.Is(err, atomicfile.ErrLocked) {
			return poll.Permanent{Err: fmt.Errorf("lock %s: %w", path, err)}
		}
		return err
	})
	if err == nil {
		return blockDevice{f}, nil
	}
	f.Close()
	switch {
	case !errors.Is(err, atomicfile.ErrLocked):
		return nil, err
	case ctx.Err() != nil:
		return nil, fmt.Errorf("the target disk is locked by another process: %s: %w", path, ctx.Err())
	}
	return nil, fmt.Errorf("another program kept the target disk %s locked for %v", path, diskLockWait)
}

// blkrrpart is the BLKRRPART ioctl. The kernel allows it for the process that has the disk open
// exclusively.
const blkrrpart = 0x125f

func (d blockDevice) RereadPartitions() error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, d.Fd(), blkrrpart, 0); errno != 0 {
		return fmt.Errorf("reread the partition table of %s: %w", d.Name(), errno)
	}
	return nil
}

// mib is the size of the areas at the start and end of a disk that are zeroed to remove its
// partition tables.
const mib = 1 << 20

// wipe removes the target's partition tables and the signatures at its start. It zeroes both copies
// of the GPT and the first MiB of the disk, where most file systems and volume managers have their
// signatures.
func (i *Installer) wipe(ctx context.Context, target storage.BlockDisk) (err error) {
	if err := i.change("wipe the target disk"); err != nil {
		return err
	}
	f, err := i.OpenDisk(ctx, target.Device)
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("the target disk %s is in use: one of its partitions is mounted or held by another device", target)
	}
	if err != nil {
		return fmt.Errorf("open the target disk: %w", err)
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	zero := make([]byte, mib)
	if _, err := f.WriteAt(zero, 0); err != nil {
		return fmt.Errorf("clear the start of the target disk: %w", err)
	}
	if size := int64(target.Identity.Size); size >= 2*mib {
		if _, err := f.WriteAt(zero, size-mib); err != nil {
			return fmt.Errorf("clear the end of the target disk: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	// The kernel still knows the disk's old partitions.
	return f.RereadPartitions()
}
