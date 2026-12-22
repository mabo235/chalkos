package atomicfile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestWriteFileCreatesWithPerm(t *testing.T) {
	for _, perm := range []fs.FileMode{0o600, 0o644, 0o755} {
		path := filepath.Join(t.TempDir(), "a", "b", "file")
		if err := WriteFile(path, []byte("data"), perm); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != perm {
			t.Errorf("mode %v, want %v", info.Mode().Perm(), perm)
		}
		assertContent(t, path, "data")
		assertOnly(t, filepath.Dir(path), "file")
	}
}

func TestWriteFileReplacesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("old content, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertContent(t, path, "new")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	assertOnly(t, dir, "file")
}

func TestWriteFileLeavesNoTemporaryFileOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	// A rename cannot replace a directory that is not empty.
	if err := os.MkdirAll(filepath.Join(path, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("data"), 0o644); err == nil {
		t.Fatal("WriteFile over a directory succeeded")
	}
	assertOnly(t, dir, "file")
}

// If the file was replaced but its directory cannot be synced, the write fails with a ReplacedError
// and the file has the new content.
func TestWriteFileThatFailsAfterTheReplacement(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens what it cannot read")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	// Without read permission, the file can be created in the directory but the directory cannot be
	// opened for the sync.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	err := WriteFile(path, []byte("data"), 0o644)
	if _, ok := errors.AsType[*ReplacedError](err); !ok || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want a replacement whose sync failed", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "data" {
		t.Errorf("file holds %q, %v, want the new content", got, err)
	}
}

func TestStageLeavesTheFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmp, err := Stage(path, []byte("new"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(tmp) != dir {
		t.Errorf("staged in %s, want %s", filepath.Dir(tmp), dir)
	}
	assertContent(t, path, "old")
	assertContent(t, tmp, "new")
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}
}

// assertOnly fails unless dir contains exactly the given names.
func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != len(names) {
		t.Fatalf("%s holds %v, want %v", dir, got, names)
	}
	for i := range got {
		if got[i] != names[i] {
			t.Fatalf("%s holds %v, want %v", dir, got, names)
		}
	}
}

func TestCreateNewRemovesPartialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	err := createNew(path, 0o600, func(w io.Writer) error {
		w.Write([]byte("half a sec"))
		return errors.New("disk full")
	})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the partial file is left: %v", err)
	}
	if err := WriteNew(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteNew(path, []byte("other"), 0o600); err == nil {
		t.Error("overwrote an existing file")
	}
	if got, _ := os.ReadFile(path); string(got) != "data" {
		t.Errorf("file = %q, want the existing file kept", got)
	}
}

// MkdirAll syncs the parent of each directory after creating it, so that the whole path to a new
// directory survives a crash.
func TestMkdirAllSyncsEachCreatedDirectorysParent(t *testing.T) {
	root := t.TempDir()
	var synced []string
	sync := func(dir string) error {
		synced = append(synced, dir)
		return SyncDir(dir)
	}
	dir := filepath.Join(root, "a", "b", "c")
	if err := mkdirAll(dir, 0o700, sync); err != nil {
		t.Fatal(err)
	}
	want := []string{root, filepath.Join(root, "a"), filepath.Join(root, "a", "b")}
	if !slices.Equal(synced, want) {
		t.Errorf("synced %v, want %v", synced, want)
	}
	for _, d := range []string{filepath.Join(root, "a"), filepath.Join(root, "a", "b"), dir} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s has mode %v, want a directory with 0700", d, info.Mode())
		}
	}

	// Existing directories are not synced.
	synced = nil
	if err := mkdirAll(dir, 0o700, sync); err != nil {
		t.Fatal(err)
	}
	if err := mkdirAll(filepath.Join(root, "a", "b", "d"), 0o700, sync); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(root, "a", "b")}; !slices.Equal(synced, want) {
		t.Errorf("synced %v, want only the parent of the one new directory %v", synced, want)
	}
}

// After a failed sync, MkdirAll removes the directories it created. A retry then creates them again
// and syncs every parent.
func TestMkdirAllRetriesTheSyncsAFailureLeft(t *testing.T) {
	errSync := errors.New("sync failed")
	for fail := range 3 {
		root := t.TempDir()
		dir := filepath.Join(root, "a", "b", "c")
		calls := 0
		failing := func(dir string) error {
			if calls++; calls > fail {
				return errSync
			}
			return SyncDir(dir)
		}
		if err := mkdirAll(dir, 0o755, failing); !errors.Is(err, errSync) {
			t.Fatalf("sync %d failing: err = %v, want the failed sync", fail+1, err)
		}
		assertOnly(t, root)

		var synced []string
		sync := func(dir string) error {
			synced = append(synced, dir)
			return SyncDir(dir)
		}
		if err := mkdirAll(dir, 0o755, sync); err != nil {
			t.Fatal(err)
		}
		want := []string{root, filepath.Join(root, "a"), filepath.Join(root, "a", "b")}
		if !slices.Equal(synced, want) {
			t.Errorf("sync %d failing: retry synced %v, want %v", fail+1, synced, want)
		}
	}
}

// When another process creates a directory while MkdirAll runs, its parent is synced, because that
// process may not have done so yet.
func TestMkdirAllSyncsTheParentOfADirectoryCreatedMeanwhile(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "a", "b")
	var synced []string
	sync := func(dir string) error {
		synced = append(synced, dir)
		if dir == root {
			// Another process creates b once a is in place.
			if err := os.Mkdir(b, 0o755); err != nil {
				return err
			}
		}
		return SyncDir(dir)
	}
	if err := mkdirAll(filepath.Join(b, "c"), 0o755, sync); err != nil {
		t.Fatal(err)
	}
	if want := []string{root, a, b}; !slices.Equal(synced, want) {
		t.Errorf("synced %v, want %v", synced, want)
	}
}

// Like os.MkdirAll, MkdirAll does not clean the path: "x/../leaf" creates x and leaf. Trailing
// separators make no difference.
func TestMkdirAllCreatesWhatOSMkdirAllCreates(t *testing.T) {
	for _, path := range []string{"missing/x/../leaf", "a/b/", "a//b//", "a/./b", "a"} {
		want, got := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(want+"/"+path, 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q): %v", path, err)
		}
		if err := MkdirAll(got+"/"+path, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", path, err)
		}
		if w, g := dirsUnder(t, want), dirsUnder(t, got); !slices.Equal(g, w) {
			t.Errorf("MkdirAll(%q) created %v, want %v", path, g, w)
		}
	}
}

// dirsUnder lists the directories below root, relative to it.
func dirsUnder(t *testing.T, root string) []string {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != root {
			rel, _ := filepath.Rel(root, path)
			dirs = append(dirs, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestMkdirAllRefusesAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(path, "dir"), 0o755); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("err = %v, want ENOTDIR", err)
	}
	if err := MkdirAll(path, 0o755); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("err = %v, want ENOTDIR", err)
	}
}

// The first write into a new directory fails when that directory's parent cannot be synced, because
// the file would not survive a crash.
func TestWriteFileFailsWhenANewDirectoryCannotBeSynced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens what it cannot read")
	}
	parent := t.TempDir()
	// Without read permission, the directory can be created in the parent but the parent cannot be
	// opened for the sync.
	if err := os.Chmod(parent, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })
	err := WriteFile(filepath.Join(parent, "run", "file"), []byte("data"), 0o644)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the failed sync of the parent", err)
	}
}

// A write into an existing directory syncs only the file and that directory.
func TestWriteFileIntoAnExistingDirectoryLeavesItsParentAlone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens what it cannot read")
	}
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The parent cannot be opened, so syncing it would fail the write.
	if err := os.Chmod(parent, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })
	path := filepath.Join(parent, "run", "file")
	if err := WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertContent(t, path, "data")
}
