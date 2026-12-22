package rotationtest

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk/rotation"
)

// Store is an in-memory rotation.Store for tests that run Driver.Step without a secrets file. Load
// and Save copy the secrets, as those of a real Store do. The version is the number of saves, as a
// string. A test can set Conflict or Fail between Steps to make the next Save fail.
type Store struct {
	mu          sync.Mutex
	secrets     clustersecrets.Secrets
	version     int
	transitions []rotation.Transition

	// Conflict makes the next Save fail with ErrConflict, as if another writer had saved first.
	// That Save stores nothing, keeps the version and clears Conflict.
	Conflict bool
	// Fail, when set, makes the next Save fail with this error, like a store that does not answer.
	// That Save stores nothing and clears Fail.
	Fail error
}

var _ rotation.Store = (*Store)(nil)

// NewStore returns a Store with a copy of s at version 0.
func NewStore(t *testing.T, s clustersecrets.Secrets) *Store {
	t.Helper()
	c, err := s.Clone()
	if err != nil {
		t.Fatal(err)
	}
	return &Store{secrets: c}
}

// Load returns a copy of the stored secrets and their version.
func (s *Store) Load(context.Context) (clustersecrets.Secrets, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.secrets.Clone()
	return c, strconv.Itoa(s.version), err
}

// Save stores a copy of secrets and increases the version. It fails if Conflict or Fail is set, or
// if version is not the current one.
func (s *Store) Save(_ context.Context, secrets clustersecrets.Secrets, version string, t rotation.Transition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Fail; err != nil {
		s.Fail = nil
		return err
	}
	if s.Conflict {
		s.Conflict = false
		return rotation.ErrConflict
	}
	if version != strconv.Itoa(s.version) {
		return rotation.ErrConflict
	}
	c, err := secrets.Clone()
	if err != nil {
		return err
	}
	s.secrets = c
	s.version++
	s.transitions = append(s.transitions, t)
	return nil
}

// Secrets returns a copy of the stored secrets.
func (s *Store) Secrets() clustersecrets.Secrets {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _ := s.secrets.Clone()
	return c
}

// Transitions returns the transitions of the successful saves, in order.
func (s *Store) Transitions() []rotation.Transition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.transitions)
}

// FileStore is a rotation.Store for a plaintext secrets file on disk, like chalkctl's. Each Save
// locks the file, reads it again and writes the run's part into it. If Gate is set, Save waits on
// it before each write, so that a test can interleave the saves of two runs. If Saved is set, it
// receives the transition of each save once it is written.
type FileStore struct {
	Path  string
	Gate  chan struct{}
	Saved chan rotation.Transition

	mu sync.Mutex
	// read is the store version of the last loaded copy.
	read uint64
}

var _ rotation.Store = (*FileStore)(nil)

// Load reads the file under its lock. The version is the digest of the run's part.
func (f *FileStore) Load(context.Context) (clustersecrets.Secrets, string, error) {
	s, err := clustersecrets.ReadLocked(clustersecrets.Wait{}, f.Path, clustersecrets.JSONCodec{})
	if err != nil {
		return clustersecrets.Secrets{}, "", err
	}
	f.mu.Lock()
	f.read = s.StoreVersion
	f.mu.Unlock()
	return s, clustersecrets.Part(s), nil
}

// Save waits for Gate, then writes the run's part of s into the current file and increases its
// store version.
func (f *FileStore) Save(ctx context.Context, s clustersecrets.Secrets, version string, t rotation.Transition) error {
	if f.Gate != nil {
		select {
		case <-f.Gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	read := f.read
	f.mu.Unlock()
	err := clustersecrets.Update(clustersecrets.Wait{Ctx: ctx}, f.Path, clustersecrets.JSONCodec{}, func(fresh *clustersecrets.Secrets) error {
		merged, err := clustersecrets.Merge(*fresh, s, version, read)
		if err != nil {
			return errors.Join(err, rotation.ErrConflict)
		}
		merged.StoreVersion = fresh.StoreVersion + 1
		*fresh = merged
		return nil
	})
	if err == nil && f.Saved != nil {
		f.Saved <- t
	}
	return err
}
