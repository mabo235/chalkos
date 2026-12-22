package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	sdkrotation "github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
)

// fileStore implements a rotation's Store with the secrets file.
//
// A file changed in place is locked only during each write. Load reads the file again, and Save
// merges the rotation's part into the file's current contents. Commands that change other parts,
// such as client new, can therefore write between its saves. The version is the digest of the
// rotation's part, which changes only through a run of the cluster or a manual edit.
//
// A file read from standard input or written elsewhere stays locked for the whole command. The
// version is then the number of writes by this store. If anything else changes the file,
// writeSecretsFile returns ErrChanged.
type fileStore struct {
	a    *app
	ctx  context.Context
	file *secretsFile
	// resume is the command that continues the rotation.
	resume string
	// writes counts the saves since the file was opened. It is used only without per-write locking.
	writes int
	// readVersion is the store version of the copy the rotation last loaded.
	readVersion uint64
}

var _ sdkrotation.Store = (*fileStore)(nil)

func (f *fileStore) codec(ctx context.Context) secretsCodec {
	return secretsCodec{ctx: ctx, a: f.a, sf: f.file.flags, f: f.file}
}

// Load returns a copy of the secrets. With per-write locking it reads them from the file. Otherwise
// it returns them as chalkctl last read or wrote them.
func (f *fileStore) Load(context.Context) (clustersecrets.Secrets, string, error) {
	if !f.file.perWrite {
		s, err := f.file.secrets.Clone()
		return s, strconv.Itoa(f.writes), err
	}
	s, err := clustersecrets.ReadLocked(f.a.secretsWait(f.ctx, f.file.path), f.file.path, f.codec(f.ctx))
	if err != nil {
		return clustersecrets.Secrets{}, "", err
	}
	f.file.secrets, f.readVersion = s, s.StoreVersion
	c, err := s.Clone()
	return c, clustersecrets.Part(s), err
}

// Save writes the secrets file and, like writeSecretsFile, keeps the version from before a
// rotation. It ignores the transition.
//
// Without per-write locking, writeSecretsFile updates the secrets in memory once the main file is
// written, even if writing the public half then fails. The version must advance in that case too,
// although Save returns an error. Otherwise the Save of a retry would report a conflict that does
// not exist.
func (f *fileStore) Save(_ context.Context, s clustersecrets.Secrets, version string, _ sdkrotation.Transition) error {
	if !f.file.perWrite {
		if version != strconv.Itoa(f.writes) {
			return fmt.Errorf("%s: %w", f.file.path, sdkrotation.ErrConflict)
		}
		held := f.file.secrets
		err := f.a.writeSecretsFile(f.file, s)
		if !reflect.DeepEqual(held, f.file.secrets) {
			f.writes++
		}
		return err
	}
	return f.write(f.ctx, func(fresh *clustersecrets.Secrets) error {
		merged, err := clustersecrets.Merge(*fresh, s, version, f.readVersion)
		if pe, ok := errors.AsType[*clustersecrets.PartChangedError](err); ok {
			return fmt.Errorf("%s changed since this rotation read it (store version %d → %d); run %s: %w",
				filepath.Base(f.file.path), pe.Read, pe.Have, f.resume, sdkrotation.ErrConflict)
		}
		if err != nil {
			return err
		}
		*fresh = merged
		return nil
	})
}

// write locks the file and lets change edit its current secrets. It then writes them with the next
// store version, and writes the public half before releasing the lock.
func (f *fileStore) write(ctx context.Context, change func(fresh *clustersecrets.Secrets) error) error {
	var written clustersecrets.Secrets
	rotating := false
	err := clustersecrets.Update(f.a.secretsWait(ctx, f.file.path), f.file.path, f.codec(ctx), func(fresh *clustersecrets.Secrets) error {
		rotating = fresh.Rotating()
		version := fresh.StoreVersion
		if err := change(fresh); err != nil {
			return err
		}
		fresh.StoreVersion = version + 1
		written = *fresh
		return nil
	})
	if errors.Is(err, clustersecrets.ErrChanged) {
		return fmt.Errorf("%s changed while chalkctl wrote it and was left as it is; look at what changed it, then run the command again", f.file.path)
	}
	// The codec's Written updates f.file.secrets once the main file is written. If the versions
	// differ, nothing was written.
	if written.Version == 0 || f.file.secrets.StoreVersion != written.StoreVersion {
		return err
	}
	f.readVersion, f.file.duringRotation = written.StoreVersion, rotating
	if f.file.format != clustersecrets.FormatJSON {
		f.a.sayRecipients(f.file.out, f.file.recipients)
	}
	return f.a.warnUnsynced(err)
}

// update applies change to the secrets and saves them. With per-write locking, change edits the
// file's current contents, because it changes a different part from the rotation's own.
//
// The change records something that has already happened, such as pending revocations that were
// run. The wait for the file's lock therefore continues even if ctx ends, for example on Ctrl-C.
func (f *fileStore) update(ctx context.Context, t sdkrotation.Transition, change func(s *clustersecrets.Secrets) error) error {
	if f.file.perWrite {
		return f.write(context.WithoutCancel(ctx), change)
	}
	s, version, err := f.Load(ctx)
	if err != nil {
		return err
	}
	if err := change(&s); err != nil {
		return err
	}
	return f.Save(ctx, s, version, t)
}
