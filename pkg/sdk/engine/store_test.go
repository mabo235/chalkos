package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// TestFileStoreLock proves that a second store of the same cluster is refused while the first is
// open, with the first one's holder in the error. It opens once the first is closed.
func TestFileStoreLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	first, err := OpenFileStore(dir, "lab", "chalkctl upgrade (pid 41377)")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SetHolder("chalkctl upgrade lab-20261202-43 (pid 41377)"); err != nil {
		t.Fatal(err)
	}
	_, err = OpenFileStore(dir, "lab", "chalkctl config apply (pid 2)")
	var locked *LockedError
	if !errors.As(err, &locked) || err.Error() != "another command holds "+filepath.Join(dir, "lab.lock")+": chalkctl upgrade lab-20261202-43 (pid 41377); wait for it to end" {
		t.Errorf("second open: %v", err)
	}
	if other, err := OpenFileStore(dir, "prod", "x"); err != nil {
		t.Errorf("another cluster's store: %v", err)
	} else {
		other.Close()
	}
	first.Close()
	second, err := OpenFileStore(dir, "lab", "chalkctl config apply (pid 2)")
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	second.Close()
}

// TestFileStoreSave proves that Save writes the whole record and returns a new version. A save with
// an old version fails with ErrConflict and changes nothing.
func TestFileStoreSave(t *testing.T) {
	ctx := context.Background()
	s, err := OpenFileStore(t.TempDir(), "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, version, err := s.Load(ctx)
	if rec != nil || version != "" || err != nil {
		t.Fatalf("an empty store loads %v, %q, %v", rec, version, err)
	}
	first := &Record{APIVersion: APIVersion, Cluster: "lab", Fence: RecordFence{Cluster: "lab", Generation: 1}}
	v1, err := s.Save(ctx, first, "")
	if err != nil {
		t.Fatal(err)
	}
	second := *first
	second.Fence.Generation = 2
	v2, err := s.Save(ctx, &second, v1)
	if err != nil || v2 == v1 {
		t.Fatalf("second save: %q, %v", v2, err)
	}
	if _, err := s.Save(ctx, first, v1); !errors.Is(err, ErrConflict) {
		t.Errorf("a save with a stale version: %v", err)
	}
	got, version, err := s.Load(ctx)
	if err != nil || got.Fence.Generation != 2 || version != v2 {
		t.Errorf("load %+v, %q, %v", got, version, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(s.recordPath()))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("a temporary file is left: %s", e.Name())
		}
	}
	if read, err := ReadRecord(filepath.Dir(s.recordPath()), "lab"); err != nil || read.Fence.Generation != 2 {
		t.Errorf("ReadRecord: %+v, %v", read, err)
	}
}

// TestFileStoreTrail proves that the trail gets one JSON object per line, in the trail file of the
// record's run.
func TestFileStoreTrail(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Save(ctx, &Record{ID: "lab-1"}, ""); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 2, 10, 41, 7, 0, time.UTC)
	for _, line := range []string{"w1 reboot dispatched", "w1 runs c3e8d1, found healthy"} {
		if err := s.Trail(ctx, TrailEntry{Time: at, Node: "w1", Line: line}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "lab.trails", "lab-1.jsonl"))
	want := `{"time":"2026-12-02T10:41:07Z","node":"w1","line":"w1 reboot dispatched"}` + "\n" +
		`{"time":"2026-12-02T10:41:07Z","node":"w1","line":"w1 runs c3e8d1, found healthy"}` + "\n"
	if err != nil || string(data) != want {
		t.Errorf("trail %q, %v", data, err)
	}
}

// TestMemoryStoreSave proves that a MemoryStore refuses a save with an old version, like a
// FileStore.
func TestMemoryStoreSave(t *testing.T) {
	ctx := context.Background()
	m := &MemoryStore{}
	v1, err := m.Save(ctx, &Record{APIVersion: APIVersion, Fence: RecordFence{Cluster: "lab", Generation: 1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Save(ctx, &Record{}, ""); !errors.Is(err, ErrConflict) {
		t.Errorf("a save with a stale version: %v", err)
	}
	if rec, v, err := m.Load(ctx); err != nil || v != v1 || rec.Fence.Generation != 1 {
		t.Errorf("load %+v, %q, %v", rec, v, err)
	}
}

// trailLines returns the text of each entry of trail.
func trailLines(trail []TrailEntry) []string {
	var out []string
	for _, e := range trail {
		out = append(out, e.Line)
	}
	return out
}

// trailFiles lists the trail files of cluster lab in dir.
func trailFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "lab.trails"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if _, err := os.Stat(filepath.Join(dir, "lab.trail.jsonl")); err == nil {
		names = append(names, "lab.trail.jsonl")
	}
	return names
}

// TestFileStoreTrailOfTheRun proves that ReadTrail reads the trail of the given run. Saving a
// record of another run starts a new trail and removes the old run's. Saving one of the same run
// keeps the trail.
func TestFileStoreTrailOfTheRun(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if trail, _, err := ReadTrail(dir, "lab", "lab-1"); err != nil || trail != nil {
		t.Errorf("without a trail: %v, %v", trail, err)
	}
	v, err := s.Save(ctx, &Record{ID: "lab-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 2, 10, 41, 7, 0, time.UTC)
	if err := s.Trail(ctx, TrailEntry{Time: at, Line: "w1 reboot dispatched"}); err != nil {
		t.Fatal(err)
	}
	if v, err = s.Save(ctx, &Record{ID: "lab-1", State: Stopped}, v); err != nil {
		t.Fatal(err)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-1"); err != nil || len(trail) != 1 || trail[0].Line != "w1 reboot dispatched" || !trail[0].Time.Equal(at) {
		t.Errorf("the run's trail: %+v, %v", trail, err)
	}
	if _, err = s.Save(ctx, &Record{ID: "lab-2"}, v); err != nil {
		t.Fatal(err)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-2"); err != nil || len(trail) != 0 {
		t.Errorf("the next run's trail: %+v, %v", trail, err)
	}
	if files := trailFiles(t, dir); len(files) != 0 {
		t.Errorf("trail files after the next run started: %v", files)
	}
}

// TestReadTrailAcrossARunChange proves that a command that read the record of one run does not read
// the trail of the next run if that run starts in between.
func TestReadTrailAcrossARunChange(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.Save(ctx, &Record{ID: "lab-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "lab-1 failed"}); err != nil {
		t.Fatal(err)
	}
	read, err := ReadRecord(dir, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, &Record{ID: "lab-2"}, v); err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "lab-2 started"}); err != nil {
		t.Fatal(err)
	}
	if trail, _, err := ReadTrail(dir, "lab", read.ID); err != nil || len(trail) != 0 {
		t.Errorf("the trail of %s once lab-2 started: %q, %v", read.ID, trailLines(trail), err)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-2"); err != nil || !slices.Equal(trailLines(trail), []string{"lab-2 started"}) {
		t.Errorf("the trail of lab-2: %q, %v", trailLines(trail), err)
	}
}

// TestFileStoreCrashAfterTheRecord covers a crash after the record of a new run was written but
// before the old run's trail was removed. The old trail does not become part of the new run's, and
// the next save removes it.
func TestFileStoreCrashAfterTheRecord(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, &Record{ID: "lab-1"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "lab-1 failed"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	// The command that started lab-2 replaced the record and then crashed.
	data, err := json.Marshal(&Record{APIVersion: APIVersion, ID: "lab-2", Cluster: "lab", State: Running})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lab.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-2"); err != nil || len(trail) != 0 {
		t.Errorf("the trail of lab-2: %q, %v", trailLines(trail), err)
	}
	s, err = OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, v, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.State = Stopped
	if _, err := s.Save(ctx, rec, v); err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "lab-2 resumed"}); err != nil {
		t.Fatal(err)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-2"); err != nil || !slices.Equal(trailLines(trail), []string{"lab-2 resumed"}) {
		t.Errorf("the trail of lab-2: %q, %v", trailLines(trail), err)
	}
	if files := trailFiles(t, dir); !slices.Equal(files, []string{"lab-2.jsonl"}) {
		t.Errorf("trail files: %v", files)
	}
}

// TestFileStoreFailedCleanup proves that a save succeeds even if the old run's trail cannot be
// removed. Save returns the new version, the new run's trail does not include the old lines, and a
// later save removes them.
func TestFileStoreFailedCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a directory without write permission")
	}
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.Save(ctx, &Record{ID: "lab-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "lab-1 failed"}); err != nil {
		t.Fatal(err)
	}
	trails := filepath.Join(dir, "lab.trails")
	if err := os.Chmod(trails, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(trails, 0o700) })
	v, err = s.Save(ctx, &Record{ID: "lab-2"}, v)
	if err != nil {
		t.Fatalf("a save whose cleanup failed: %v", err)
	}
	if _, loaded, err := s.Load(ctx); err != nil || loaded != v {
		t.Errorf("load %q, %v; Save returned %q", loaded, err, v)
	}
	if trail, _, err := ReadTrail(dir, "lab", "lab-2"); err != nil || len(trail) != 0 {
		t.Errorf("the trail of lab-2: %q, %v", trailLines(trail), err)
	}
	if err := os.Chmod(trails, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, &Record{ID: "lab-2", State: Stopped}, v); err != nil {
		t.Fatal(err)
	}
	if files := trailFiles(t, dir); len(files) != 0 {
		t.Errorf("trail files after the next save: %v", files)
	}
}

// appendTo appends data to the file at path.
func appendTo(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

// TestTrailAfterATornAppend covers a trail whose last line was cut short by a crash. It reads up to
// that line, with a warning that has the line's number. The next append replaces the partial line,
// and the trail then reads without a warning.
func TestTrailAfterATornAppend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenFileStore(dir, "lab", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Save(ctx, &Record{ID: "lab-1"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "w1 reboot dispatched"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lab.trails", "lab-1.jsonl")
	appendTo(t, path, `{"time":"2026-12-02T10:41:07Z","li`)
	trail, warnings, err := ReadTrail(dir, "lab", "lab-1")
	want := []string{path + " ends in line 2, which a write cut short; the trail leaves it out"}
	if err != nil || !slices.Equal(trailLines(trail), []string{"w1 reboot dispatched"}) || !slices.Equal(warnings, want) {
		t.Errorf("the torn trail: %q, %q, %v", trailLines(trail), warnings, err)
	}
	if err := s.Trail(ctx, TrailEntry{Line: "w1 runs c3e8d1, found healthy"}); err != nil {
		t.Fatal(err)
	}
	trail, warnings, err = ReadTrail(dir, "lab", "lab-1")
	if err != nil || !slices.Equal(trailLines(trail), []string{"w1 reboot dispatched", "w1 runs c3e8d1, found healthy"}) || warnings != nil {
		t.Errorf("the trail after the next append: %q, %q, %v", trailLines(trail), warnings, err)
	}
}

// TestReadTrailMalformedLine proves that a line in the trail that does not decode is left out, with
// a warning that has its number. The lines around it are still read.
func TestReadTrailMalformedLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lab.trails", "lab-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data := `{"time":"2026-12-02T10:41:07Z","line":"w1 reboot dispatched"}` + "\n" +
		`{"time":"2026-12-02T10:41` + "\n" +
		`{"time":"2026-12-02T10:42:07Z","line":"w1 runs c3e8d1, found healthy"}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	trail, warnings, err := ReadTrail(dir, "lab", "lab-1")
	want := []string{"line 2 of " + path + " does not decode, and the trail leaves it out: unexpected end of JSON input"}
	if err != nil || !slices.Equal(trailLines(trail), []string{"w1 reboot dispatched", "w1 runs c3e8d1, found healthy"}) || !slices.Equal(warnings, want) {
		t.Errorf("the trail: %q, %q, %v", trailLines(trail), warnings, err)
	}
}

// hangingStore is a store whose Trail does not return until its caller gives up.
type hangingStore struct{ *MemoryStore }

func (hangingStore) Trail(ctx context.Context, _ TrailEntry) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestTrailOfAStoreThatHangs proves that a trail that hangs delays the run only up to a time limit.
// The run finishes, warns once and saves its record.
func TestTrailOfAStoreThatHangs(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		c, e, out := acmeLab(t, d, acmeNodes(2, "")...)
		var warnings lines
		e.Warn = warnings.say
		store := hangingStore{&MemoryStore{}}
		e.Store = store
		if _, err := runAll(t, e, acmeUpgrade(c, acmeImage(t, d))); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := warnings.String(); got != "the run's trail: context deadline exceeded" {
			t.Errorf("warnings %q", got)
		}
		if rec, _, _ := store.Load(t.Context()); rec == nil || rec.State != Succeeded {
			t.Errorf("record %+v", rec)
		}
	})
}

// TestOpenFileStoreWait proves that OpenFileStoreWait waits for a run lock that another store
// holds, and reports its holder once. It opens once the other store is closed, and gives up if its
// context ends first.
func TestOpenFileStoreWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	first, err := OpenFileStore(dir, "lab", "chalkctl rotate lab/tokenKey (pid 7)")
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan string, 1)
	closed := make(chan struct{})
	opened := make(chan error, 1)
	go func() {
		s, err := OpenFileStoreWait(context.Background(), dir, "lab", "chalkctl rotate os-ca (pid 8)", func(holder string) { waited <- holder })
		select {
		case <-closed:
		default:
			err = errors.New("opened while the first store held the lock")
		}
		if s != nil {
			s.Close()
		}
		opened <- err
	}()
	if holder := <-waited; holder != "chalkctl rotate lab/tokenKey (pid 7)" {
		t.Errorf("waiting for %q", holder)
	}
	close(closed)
	first.Close()
	if err := <-opened; err != nil {
		t.Fatal(err)
	}

	held, err := OpenFileStore(dir, "lab", "chalkctl upgrade (pid 9)")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithCancel(context.Background())
	_, err = OpenFileStoreWait(ctx, dir, "lab", "chalkctl rotate os-ca (pid 10)", func(string) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("OpenFileStoreWait after its context ended = %v", err)
	}
}
