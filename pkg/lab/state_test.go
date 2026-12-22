package lab

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestLabRecordsItsName checks that the lab's name is recorded and that its state directory has the
// same name. The path of the state directory is where the lab was read from and is not recorded.
func TestLabRecordsItsName(t *testing.T) {
	dir := t.TempDir()
	if err := (&Lab{Dir: dir, Name: "mylab"}).Write(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "lab.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"name": "mylab"`) || strings.Contains(string(data), dir) {
		t.Errorf("lab.json = %s", data)
	}
	l, err := ReadLab(dir)
	if err != nil || l.Name != "mylab" || l.Dir != dir {
		t.Fatalf("ReadLab = %+v, %v", l, err)
	}
	if _, err := l.Node("cp1"); err == nil || !strings.Contains(err.Error(), "the lab mylab has no node cp1") {
		t.Errorf("Node(cp1) = %v", err)
	}
}

// TestVMConfigForwards checks that the port of the node's chalkd is forwarded first and then the
// further ports from the lab file.
func TestVMConfigForwards(t *testing.T) {
	l := &Lab{Dir: t.TempDir()}
	got := l.VMConfig(Node{Name: "cp1", ChalkdPort: 15000, Forwards: []Forward{{Host: 15005, Guest: 5000}}}).Forwards
	want := []Forward{{Host: 15000, Guest: ChalkdPort}, {Host: 15005, Guest: 5000}}
	if !slices.Equal(got, want) {
		t.Errorf("forwards = %v, want %v", got, want)
	}
}

// TestRemoveDestroyed checks that only the leftovers of failed removals are removed from the state
// root. This must also work if the path of the root has characters that are wildcards in a glob.
func TestRemoveDestroyed(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "root[x]"))
	if err := RemoveDestroyed(); err != nil {
		t.Errorf("RemoveDestroyed without a state root = %v", err)
	}
	root, _ := StateRoot()
	other := filepath.Join(base, "rootx", "chalklab", destroyedPrefix+"lab-1")
	tomb := filepath.Join(root, destroyedPrefix+"lab-1")
	kept := filepath.Join(root, "lab")
	for _, d := range []string{other, filepath.Join(tomb, "keys"), kept} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveDestroyed(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tomb); !os.IsNotExist(err) {
		t.Errorf("kept %s: %v", tomb, err)
	}
	for _, d := range []string{other, kept} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("removed %s: %v", d, err)
		}
	}
}

// TestRenameNoReplace checks that a directory is renamed to a new name but never over an existing
// one. The fallback to a normal rename is only for a file system without RENAME_NOREPLACE.
func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	old, taken, fresh := filepath.Join(dir, "old"), filepath.Join(dir, "taken"), filepath.Join(dir, "fresh")
	for _, d := range []string{old, taken} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameNoReplace(old, taken); !errors.Is(err, os.ErrExist) {
		t.Errorf("rename onto an existing directory = %v", err)
	}
	if err := renameNoReplace(old, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("renamed: %v", err)
	}
	for err, want := range map[error]bool{unix.EINVAL: true, unix.ENOSYS: true, unix.EEXIST: false, unix.EPERM: false} {
		if got := noReplaceUnsupported(err); got != want {
			t.Errorf("noReplaceUnsupported(%v) = %v, want %v", err, got, want)
		}
	}
}
