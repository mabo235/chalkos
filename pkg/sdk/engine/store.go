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

// Store keeps a cluster's run record with a version that moves on with every save, as
// rotation.Store does for secrets, and appends to the run's trail.
type Store interface {
	// Load returns the record and its version; nil and "" without one.
	Load(ctx context.Context) (rec *Record, version string, err error)
	// Save stores rec unless the stored version moved on from version, and returns the new
	// version; an error that wraps ErrConflict when it moved on.
	Save(ctx context.Context, rec *Record, version string) (string, error)
	// Trail appends e to the run's trail.
	Trail(ctx context.Context, e TrailEntry) error
}

// ErrConflict is Save's error when the record changed since it was loaded.
var ErrConflict = errors.New("the run record changed since it was loaded")

// TrailEntry is a line of a run's trail.
type TrailEntry struct {
	Time time.Time `json:"time"`
	Node string    `json:"node,omitempty"`
	Step string    `json:"step,omitempty"`
	Line string    `json:"line"`
}

// LockedError is OpenFileStore's error while another process holds the cluster's run lock.
type LockedError struct {
	// Path is the lock file, and Holder what its holder wrote in it, as "chalkctl upgrade
	// lab-20261202-43 (pid 41377)".
	Path, Holder string
}

func (e *LockedError) Error() string {
	return fmt.Sprintf("another command holds %s: %s; wait for it to end", e.Path, e.Holder)
}

// FileStore is a Store in a directory of run files: <cluster>.json, the record, and
// <cluster>.trails/<run>.jsonl, the trail of the run the record names. It holds <cluster>.lock from
// OpenFileStore until Close, so two commands on one cluster from one machine refuse each other,
// and writes the record with atomicfile.
type FileStore struct {
	dir, cluster string
	lock         *os.File

	mu sync.Mutex
	// run is the ID of the record this store loaded or saved last, whose trail Trail appends to.
	run string
}

// OpenFileStore opens the run files of cluster in dir, which it creates, and takes the cluster's
// run lock, writing holder in the lock file for a command that finds it held: a *LockedError then.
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

// OpenFileStoreWait opens cluster's run store as OpenFileStore does, but waits for a lock another
// command holds instead of failing: waiting is called once, with what the lock file says of its
// holder, when it has to wait. It returns ctx's error once ctx ends first.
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

// openLocked is the store of cluster in dir under the run lock it took, which it releases on an
// error.
func openLocked(dir, cluster, holder string, lock *os.File) (*FileStore, error) {
	s := &FileStore{dir: dir, cluster: cluster, lock: lock}
	if err := s.SetHolder(holder); err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

// SetHolder replaces what the lock file says of its holder, as once the run's ID is known. It
// writes over the old text and then cuts what is left of it, so a command that finds the lock
// held never reads the file empty.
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

// Close releases the run lock. The lock file stays, unlocked.
func (s *FileStore) Close() error { return s.lock.Close() }

// Dir is the directory of the run files.
func (s *FileStore) Dir() string { return s.dir }

func (s *FileStore) recordPath() string { return filepath.Join(s.dir, s.cluster+".json") }

// trailsDir is the directory of cluster's trails in dir.
func trailsDir(dir, cluster string) string { return filepath.Join(dir, cluster+".trails") }

// trailPath is the trail file of run, a run of cluster in dir.
func trailPath(dir, cluster, run string) string {
	return filepath.Join(trailsDir(dir, cluster), run+".jsonl")
}

// version is the version of a record's content, a hash of it.
func version(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readRecordFile reads the record at path and its version; nil and "" without one.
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

// Save replaces the record whole, synced, unless it moved on from version, and then removes the
// trails of every other run.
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

// Trail appends e to the trail file of the record's run, synced.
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
		// The run's first line creates its trail file, and the trails directory with it.
		return atomicfile.WriteFile(path, line, 0o600)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	// A last line a crash or a failed write cut short goes, so the new line does not join it.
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

// wholeLines is the length of the lines of f that end in a newline: all of f unless its last line
// does not.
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

// ReadRecord reads the record of cluster in dir without the run lock, for a command that only
// shows it; nil without one.
func ReadRecord(dir, cluster string) (*Record, error) {
	rec, _, err := readRecordFile(filepath.Join(dir, cluster+".json"))
	return rec, err
}

// ReadTrail reads the trail of run, a run of cluster in dir, which a FileStore wrote; none without
// one. A malformed line or a torn last append is skipped with a warning.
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

// MemoryStore is a Store in memory, for a run whose record nothing reads later, and for tests.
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
