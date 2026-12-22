package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// Store keeps a cluster's run record and appends to the run's trail. The record has a version that
// changes with every save, as in rotation.Store for secrets.
type Store interface {
	// Load returns the record and its version, or nil and "" if there is none.
	Load(ctx context.Context) (rec *Record, version string, err error)
	// Save stores rec and returns the new version. If the stored version is no longer version, it
	// stores nothing and the error wraps ErrConflict.
	Save(ctx context.Context, rec *Record, version string) (string, error)
	// Trail appends e to the run's trail.
	Trail(ctx context.Context, e TrailEntry) error
}

// ErrConflict is the error of Save if the record has changed since it was loaded.
var ErrConflict = errors.New("the run record changed since it was loaded")

// TrailEntry is a line of a run's trail.
type TrailEntry struct {
	Time time.Time `json:"time"`
	Node string    `json:"node,omitempty"`
	Step string    `json:"step,omitempty"`
	Line string    `json:"line"`
}

// LockedError is the error of OpenFileStore while another process holds the cluster's run lock.
type LockedError struct {
	// Path is the lock file. Holder is the text that its holder wrote in it, for example "chalkctl
	// upgrade lab-20261202-43 (pid 41377)".
	Path, Holder string
}

func (e *LockedError) Error() string {
	return fmt.Sprintf("another command holds %s: %s; wait for it to end", e.Path, e.Holder)
}

// FileStore is a Store in a directory of run files. The record is in <cluster>.json and is written
// with atomicfile. The trail of the record's run is in <cluster>.trails/<run>.jsonl. The store
// holds <cluster>.lock from OpenFileStore until Close, so that two commands on one machine cannot
// change the same cluster at once.
type FileStore struct {
	dir, cluster string
	lock         *os.File

	mu sync.Mutex
	// run is the ID of the record that this store last loaded or saved. Trail appends to this run's
	// trail.
	run string
}

// OpenFileStore opens the run files of cluster in dir, creates dir if needed, and takes the
// cluster's run lock. It writes holder to the lock file, for other commands that find it locked. If
// the lock is already held, the error is a *LockedError.
func OpenFileStore(dir, cluster, holder string) (*FileStore, error) {
	if err := atomicfile.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("the run directory: %w", err)
	}
	path := filepath.Join(dir, cluster+".lock")
	lock, err := atomicfile.Lock(path, 0o600, false)
	if errors.Is(err, atomicfile.ErrLocked) {
		data, _ := os.ReadFile(path)
		return nil, &LockedError{Path: path, Holder: strings.TrimSpace(string(data))}
	}
	if err != nil {
		return nil, fmt.Errorf("the run lock: %w", err)
	}
	return openLocked(dir, cluster, holder, lock)
}

// OpenFileStoreWait is like OpenFileStore, but waits if another command holds the lock. It then
// calls waiting once, with the holder's text from the lock file. If ctx ends first, it returns
// ctx's error.
func OpenFileStoreWait(ctx context.Context, dir, cluster, holder string, waiting func(holder string)) (*FileStore, error) {
	s, err := OpenFileStore(dir, cluster, holder)
	locked, ok := errors.AsType[*LockedError](err)
	if !ok {
		return s, err
	}
	if waiting != nil {
		waiting(locked.Holder)
	}
	lock, err := atomicfile.LockContext(ctx, filepath.Join(dir, cluster+".lock"), 0o600)
	if err != nil {
		return nil, fmt.Errorf("the run lock: %w", err)
	}
	return openLocked(dir, cluster, holder, lock)
}

// openLocked returns the store of cluster in dir for the run lock that was taken. On an error it
// releases the lock.
func openLocked(dir, cluster, holder string, lock *os.File) (*FileStore, error) {
	s := &FileStore{dir: dir, cluster: cluster, lock: lock}
	if err := s.SetHolder(holder); err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

// SetHolder replaces the holder's text in the lock file, for example once the run's ID is known. It
// overwrites the old text first and then cuts off the rest, so that another command never reads an
// empty file.
func (s *FileStore) SetHolder(holder string) error {
	data := []byte(holder + "\n")
	if _, err := s.lock.WriteAt(data, 0); err != nil {
		return err
	}
	if err := s.lock.Truncate(int64(len(data))); err != nil {
		return err
	}
	return s.lock.Sync()
}

// Close releases the run lock. The lock file is not removed.
func (s *FileStore) Close() error { return s.lock.Close() }

// Dir returns the directory of the run files.
func (s *FileStore) Dir() string { return s.dir }

func (s *FileStore) recordPath() string { return filepath.Join(s.dir, s.cluster+".json") }

// trailsDir returns the directory of cluster's trails in dir.
func trailsDir(dir, cluster string) string { return filepath.Join(dir, cluster+".trails") }

// trailPath returns the trail file of a run of cluster in dir.
func trailPath(dir, cluster, run string) string {
	return filepath.Join(trailsDir(dir, cluster), run+".jsonl")
}

// version returns the version of a record's content, which is its hash.
func version(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readRecordFile reads the record at path and its version. It returns nil and "" if there is none.
func readRecordFile(path string) (*Record, string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, "", fmt.Errorf("the run record %s: %w", path, err)
	}
	return &rec, version(data), nil
}

// Load reads the record.
func (s *FileStore) Load(context.Context) (*Record, string, error) {
	rec, v, err := readRecordFile(s.recordPath())
	if rec != nil {
		s.mu.Lock()
		s.run = rec.ID
		s.mu.Unlock()
	}
	return rec, v, err
}

// Save replaces the whole record and syncs it, unless its version is no longer v. It then removes
// the trails of every other run.
func (s *FileStore) Save(_ context.Context, rec *Record, v string) (string, error) {
	_, current, err := readRecordFile(s.recordPath())
	if err != nil {
		return "", err
	}
	if current != v {
		return "", ErrConflict
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if err := atomicfile.WriteFile(s.recordPath(), data, 0o600); err != nil {
		return "", fmt.Errorf("the run record: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = rec.ID
	s.collectTrails()
	return version(data), nil
}

// collectTrails removes older runs' trails after the record is durable.
func (s *FileStore) collectTrails() {
	entries, _ := os.ReadDir(trailsDir(s.dir, s.cluster))
	for _, e := range entries {
		if s.run == "" || e.Name() != s.run+".jsonl" {
			os.Remove(filepath.Join(trailsDir(s.dir, s.cluster), e.Name()))
		}
	}
}

// Trail appends e to the trail file of the record's run and syncs it.
func (s *FileStore) Trail(_ context.Context, e TrailEntry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == "" {
		return errors.New("no run record names the run of the trail")
	}
	path := trailPath(s.dir, s.cluster, s.run)
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		// The first line of a run creates its trail file and, if needed, the trails directory.
		return atomicfile.WriteFile(path, line, 0o600)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	// A crash or a failed write may have left an incomplete last line. Remove it, so that the new
	// line is not joined to it.
	end, err := wholeLines(f)
	if err != nil {
		return err
	}
	if err := f.Truncate(end); err != nil {
		return err
	}
	if _, err := f.WriteAt(line, end); err != nil {
		return err
	}
	return f.Sync()
}

// wholeLines returns the length of f up to its last newline, which leaves out an incomplete last
// line.
func wholeLines(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return 0, err
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, info.Size()-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return info.Size(), nil
	}
	data, err := io.ReadAll(io.NewSectionReader(f, 0, info.Size()))
	if err != nil {
		return 0, err
	}
	return int64(bytes.LastIndexByte(data, '\n') + 1), nil
}

// ReadRecord reads the record of cluster in dir without the run lock, for a command that only shows
// it. It returns nil if there is none.
func ReadRecord(dir, cluster string) (*Record, error) {
	rec, _, err := readRecordFile(filepath.Join(dir, cluster+".json"))
	return rec, err
}

// ReadTrail reads the trail that a FileStore wrote for a run of cluster in dir. It returns none if
// there is no trail. A malformed line or an incomplete last line is left out with a warning.
func ReadTrail(dir, cluster, run string) (trail []TrailEntry, warnings []string, err error) {
	if run == "" {
		return nil, nil, nil
	}
	path := trailPath(dir, cluster, run)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	n := 0
	for line := range bytes.Lines(data) {
		n++
		line, whole := bytes.CutSuffix(line, []byte("\n"))
		if !whole {
			warnings = append(warnings, fmt.Sprintf("%s ends in line %d, which a write cut short; the trail leaves it out", path, n))
			break
		}
		var e TrailEntry
		if err := json.Unmarshal(line, &e); err != nil {
			warnings = append(warnings, fmt.Sprintf("line %d of %s does not decode, and the trail leaves it out: %v", n, path, err))
			continue
		}
		trail = append(trail, e)
	}
	return trail, warnings, nil
}

// MemoryStore is a Store in memory. It is for tests and for runs whose record is not needed later.
type MemoryStore struct {
	mu      sync.Mutex
	rec     []byte
	version int
	// Trails are the trail's entries, in order.
	Trails []TrailEntry
}

func (m *MemoryStore) Load(context.Context) (*Record, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil {
		return nil, "", nil
	}
	var rec Record
	if err := json.Unmarshal(m.rec, &rec); err != nil {
		return nil, "", err
	}
	return &rec, fmt.Sprint(m.version), nil
}

func (m *MemoryStore) Save(_ context.Context, rec *Record, version string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := ""
	if m.rec != nil {
		current = fmt.Sprint(m.version)
	}
	if current != version {
		return "", ErrConflict
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	m.rec = data
	m.version++
	return fmt.Sprint(m.version), nil
}

func (m *MemoryStore) Trail(_ context.Context, e TrailEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Trails = append(m.Trails, e)
	return nil
}
