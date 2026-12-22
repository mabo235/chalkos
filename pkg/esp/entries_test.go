package esp

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/uki/ukitest"
)

// TestGeneration checks that the generation is read from an entry's ID, in upper or lower case,
// whether or not the name had a tries counter. Names of another image and names without a canonical
// number have no generation.
func TestGeneration(t *testing.T) {
	for file, want := range map[string]uint64{
		"chalkos_1.efi":                    1,
		"chalkos_12.efi":                   12,
		"chalkos_3+2.efi":                  3,
		"chalkos_3+0-3.efi":                3,
		"CHALKOS_4.EFI":                    4,
		"chalkos_18446744073709551615.efi": math.MaxUint64,
		"chalkos_18446744073709551616.efi": 0,
		"chalkos.efi":                      0,
		"chalkos_0.efi":                    0,
		"chalkos_07.efi":                   0,
		"chalkos_+5.efi":                   0,
		"chalkos_0.2.0.efi":                0,
		"chalkos_2a.efi":                   0,
		"rescue_2.efi":                     0,
		"chalkos-installer_1.efi":          0,
	} {
		id, _, _ := parseEntryName(file)
		if got := EntryGeneration(id, "chalkos"); got != want {
			t.Errorf("the generation of %s = %d, want %d", file, got, want)
		}
	}
}

// TestNextGeneration checks that an upgrade's entry gets a generation one above the highest in any
// of the image's names, whatever the UKI contains. Names without a generation are ignored.
func TestNextGeneration(t *testing.T) {
	entry := func(file, imageID string) Entry {
		id, _, _ := parseEntryName(file)
		return Entry{File: file, ID: id, ImageID: imageID}
	}
	for _, tc := range []struct {
		name    string
		entries []Entry
		want    uint64
	}{
		{"no entry", nil, 1},
		{"one entry", []Entry{entry("chalkos_1.efi", "chalkos")}, 2},
		{"in any order", []Entry{entry("chalkos_9.efi", "chalkos"), entry("chalkos_10+3.efi", "chalkos"), entry("chalkos_2.efi", "chalkos")}, 11},
		{"a name without one", []Entry{entry("chalkos.efi", "chalkos"), entry("chalkos_3.efi", "chalkos")}, 4},
		{"another image's", []Entry{entry("rescue_7.efi", "rescue"), entry("chalkos_3.efi", "chalkos")}, 4},
		// systemd-boot orders the entry by its name, whatever it boots.
		{"an unreadable UKI", []Entry{entry("chalkos_8.efi", ""), entry("chalkos_3.efi", "chalkos")}, 9},
		{"another image's under the image's name", []Entry{entry("chalkos_8.efi", "rescue"), entry("chalkos_3.efi", "chalkos")}, 9},
		{"leading zeros", []Entry{entry("chalkos_0012.efi", ""), entry("chalkos_3.efi", "chalkos")}, 13},
		{"a huge generation", []Entry{entry("chalkos_18446744073709551614.efi", "chalkos")}, math.MaxUint64},
	} {
		got, err := NextGeneration(tc.entries, "chalkos")
		if err != nil || got != tc.want {
			t.Errorf("%s: the next generation = %d, %v, want %d", tc.name, got, err, tc.want)
		}
	}
	for _, file := range []string{"chalkos_18446744073709551615.efi", "chalkos_18446744073709551616.efi", "chalkos_000099999999999999999999999.efi"} {
		if got, err := NextGeneration([]Entry{entry(file, "")}, "chalkos"); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("past %s: the next generation = %d, %v, want it refused", file, got, err)
		}
	}
}

// TestStagedEntry checks which entry boots next: the image's highest generation, unless it is the
// booted entry, is bad or boots the booted store. It may have no tries counter, as after a rollback
// from a boot that was not found healthy.
func TestStagedEntry(t *testing.T) {
	entry := func(file string, generation uint64, left int) Entry {
		id, _, _ := parseEntryName(file)
		return Entry{File: file, ID: id, ImageID: "chalkos", Generation: generation, TriesLeft: left}
	}
	booted := entry("chalkos_2.efi", 2, -1)
	booted.RootHash = []byte{2}
	for _, tc := range []struct {
		name    string
		entries []Entry
		want    string
	}{
		{"staged", []Entry{booted, entry("chalkos_3+3.efi", 3, 3)}, "chalkos_3+3.efi"},
		{"counted once", []Entry{booted, entry("chalkos_3+2-1.efi", 3, 2)}, "chalkos_3+2-1.efi"},
		{"its tries used up", []Entry{booted, entry("chalkos_3+0-3.efi", 3, 0)}, ""},
		{"the booted entry the highest", []Entry{entry("chalkos_1.efi", 1, -1), booted}, ""},
		{"an uncounted entry above the booted one", []Entry{booted, entry("chalkos_3.efi", 3, -1)}, "chalkos_3.efi"},
		{"another image's above", []Entry{booted, {File: "rescue_9+3.efi", ID: "rescue_9.efi", ImageID: "rescue", Generation: 9, TriesLeft: 3}}, ""},
		// systemd-boot boots the entry with the highest name first, whatever its UKI contains.
		{"an unreadable UKI above", []Entry{booted, entry("chalkos_3+3.efi", 3, 3), {File: "chalkos_4.efi", ID: "chalkos_4.efi", TriesLeft: -1}}, ""},
		{"a generation past a uint64 above", []Entry{booted, entry("chalkos_3+3.efi", 3, 3), {File: "chalkos_99999999999999999999.efi", ID: "chalkos_99999999999999999999.efi", TriesLeft: -1}}, ""},
		// chalkd must not rely on how systemd-boot orders two entries of the same generation.
		{"two names of the highest generation", []Entry{booted, entry("chalkos_06+3.efi", 0, 3), entry("chalkos_6+3.efi", 6, 3)}, ""},
		{"a lower generation twice", []Entry{booted, entry("chalkos_02+3.efi", 0, 3), entry("chalkos_3+3.efi", 3, 3)}, "chalkos_3+3.efi"},
		// The running image boots next again. This happens after a lower entry was picked in the
		// boot menu.
		{"an entry of the booted store above", []Entry{booted, {File: "chalkos_3.efi", ID: "chalkos_3.efi", ImageID: "chalkos", Generation: 3, TriesLeft: -1, RootHash: booted.RootHash}}, ""},
	} {
		got, ok := StagedEntry(tc.entries, "chalkos", booted)
		if got.File != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: staged %q, %v, want %q", tc.name, got.File, ok, tc.want)
		}
	}
}

// TestTriesCounter checks that the tries counter is read like systemd-boot does it. If a number
// does not fit an int32, there is no counter and the whole name is the entry's ID.
func TestTriesCounter(t *testing.T) {
	for _, tc := range []struct {
		file, id   string
		left, done int
	}{
		{"chalkos_2+3.efi", "chalkos_2.efi", 3, 0},
		{"chalkos_2+1-2.efi", "chalkos_2.efi", 1, 2},
		{"chalkos_2+2147483647-2147483647.efi", "chalkos_2.efi", math.MaxInt32, math.MaxInt32},
		{"chalkos_2+2147483648.efi", "chalkos_2+2147483648.efi", -1, -1},
		{"chalkos_2+1-2147483648.efi", "chalkos_2+1-2147483648.efi", -1, -1},
		{"chalkos_2+99999999999999999999.efi", "chalkos_2+99999999999999999999.efi", -1, -1},
		{"chalkos_2.efi", "chalkos_2.efi", -1, -1},
	} {
		id, left, done := parseEntryName(tc.file)
		if id != tc.id || left != tc.left || done != tc.done {
			t.Errorf("%s: %s, %d, %d; want %s, %d, %d", tc.file, id, left, done, tc.id, tc.left, tc.done)
		}
		if Counted(tc.file) != (tc.left >= 0) {
			t.Errorf("%s: counted %v", tc.file, Counted(tc.file))
		}
	}
}

// testUKI returns a UKI of the image chalkos that boots the store with the given root hash.
func testUKI(root []byte) []byte {
	return ukitest.UKI(map[string]string{"IMAGE_ID": "chalkos", "IMAGE_VERSION": "", "CHALKOS_PLATFORM": "metal", "CHALKOS_BOOT_TRIES": "3"}, fmt.Sprintf("init=/nix/store/x/init usrhash=%x", root))
}

// writeUKIs writes the files to /EFI/Linux of a new ESP and returns the paths of the ESP and of
// that directory.
func writeUKIs(t *testing.T, files map[string][]byte) (esp, dir string) {
	t.Helper()
	esp = t.TempDir()
	dir = filepath.Join(esp, LinuxDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return esp, dir
}

// TestEntriesWhileBlessed checks that the UKIs are listed again if one is renamed while they are
// read. systemd-bless-boot does this to the booted UKI after its boot was found healthy.
func TestEntriesWhileBlessed(t *testing.T) {
	root := bytes.Repeat([]byte{0xb}, 32)
	ukiData := testUKI(root)
	esp, dir := writeUKIs(t, map[string][]byte{"chalkos_2+2-1.efi": ukiData})
	blessed := false
	list, err := entries(esp, func(path string) (*os.File, error) {
		if !blessed {
			blessed = true
			if err := os.Rename(path, filepath.Join(dir, "chalkos_2.efi")); err != nil {
				t.Fatal(err)
			}
		}
		return os.Open(path)
	})
	if err != nil || len(list) != 1 || list[0].File != "chalkos_2.efi" || list[0].Generation != 2 || list[0].TriesLeft != -1 {
		t.Errorf("entries = %+v, %v", list, err)
	}
}

// TestEntriesReadErrors checks that a file that is not a UKI is listed as not readable. A UKI that
// cannot be opened or read is an error, because it is then unknown which store it boots.
func TestEntriesReadErrors(t *testing.T) {
	root := bytes.Repeat([]byte{0xb}, 32)
	ukiData := testUKI(root)
	esp, dir := writeUKIs(t, map[string][]byte{"chalkos_1.efi": ukiData, "chalkos_2.efi": []byte("not a UKI")})
	list, err := entries(esp, os.Open)
	if err != nil || len(list) != 2 || !list[0].Readable || !bytes.Equal(list[0].RootHash, root) || list[1].Readable || list[1].RootHash != nil {
		t.Fatalf("entries = %+v, %v", list, err)
	}
	for _, tc := range []struct {
		name string
		open func(string) (*os.File, error)
		want error
	}{
		{"open", func(string) (*os.File, error) { return nil, syscall.EACCES }, syscall.EACCES},
		// Reading a directory fails, like reading from a broken file system.
		{"read", func(string) (*os.File, error) { return os.Open(dir) }, syscall.EISDIR},
	} {
		if list, err := entries(esp, tc.open); !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "chalkos_1.efi on the ESP") {
			t.Errorf("entries failing to %s = %+v, %v; want %v", tc.name, list, err, tc.want)
		}
	}
}
