package chalkctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestOpenImageForInstall proves that an image for an install is read with its boot loader, and one
// for an upgrade without.
func TestOpenImageForInstall(t *testing.T) {
	path := testUpgradeImage(t, "w-metal", "0.2.0")

	img, err := openImage(context.Background(), nil, path, true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	loader, err := os.ReadFile(img.BootLoader)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(loader)
	if b := img.header.BootLoader; b == nil || b.Size != uint64(len(loader)) || !bytes.Equal(b.Sha256, sum[:]) {
		t.Errorf("the header names the boot loader %v, want %d bytes", b, len(loader))
	}
	if img.header.Architecture != "x86-64" {
		t.Errorf("the header names the architecture %q, want x86-64", img.header.Architecture)
	}
	parts, done, err := img.Stream()
	if err != nil {
		t.Fatal(err)
	}
	var sent bytes.Buffer
	if _, err := sent.ReadFrom(parts); err != nil {
		t.Fatal(err)
	}
	done()
	if uint64(sent.Len()) != img.Size() || !bytes.HasSuffix(sent.Bytes(), loader) {
		t.Errorf("sent %d bytes, want %d ending in the boot loader", sent.Len(), img.Size())
	}

	upgrade, err := openImage(context.Background(), nil, path, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer upgrade.Close()
	if upgrade.header.BootLoader != nil || upgrade.BootLoader != "" {
		t.Error("an upgrade's image brings a boot loader")
	}
}

// TestOpenImageTrustsOnlyItsOwnMetadata proves that the revision and tag are taken from the
// metadata.json beside a raw image only if it has the image's root hash. A raw image copied next to
// another image's metadata, of any schema version, opens without them, and a warning names the
// file. Without a metadata.json there is no warning.
func TestOpenImageTrustsOnlyItsOwnMetadata(t *testing.T) {
	path := testUpgradeImage(t, "w-metal", "0.2.0")
	root := hex.EncodeToString(rootOf(t, path))
	for _, tc := range []struct {
		name, metadata string
		want           bool
	}{
		{"its root hash", `{"schemaVersion": 0, "rootHash": "` + root + `", "revision": "a1b2c3", "tag": "v1.5.0"}`, true},
		{"its root hash in upper case", `{"schemaVersion": 0, "rootHash": "` + strings.ToUpper(root) + `", "revision": "a1b2c3", "tag": "v1.5.0"}`, true},
		{"another root hash", `{"schemaVersion": 0, "rootHash": "` + strings.Repeat("ab", 32) + `", "revision": "a1b2c3", "tag": "v1.5.0"}`, false},
		{"another root hash and schema version", `{"schemaVersion": 9, "rootHash": "` + strings.Repeat("ab", 32) + `", "revision": "a1b2c3", "tag": "v1.5.0"}`, false},
		{"no root hash", `{"schemaVersion": 0, "revision": "a1b2c3", "tag": "v1.5.0"}`, false},
		{"no JSON", `revision=a1b2c3`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, filepath.Join(path, "metadata.json"), tc.metadata)
			var stderr bytes.Buffer
			img, err := openImage(context.Background(), nil, path, false, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			defer img.Close()
			if got := img.header.Revision == "a1b2c3" && img.header.Tag == "v1.5.0"; got != tc.want || !tc.want && (img.header.Revision != "" || img.header.Tag != "") {
				t.Errorf("revision %q and tag %q; want them named: %v", img.header.Revision, img.header.Tag, tc.want)
			}
			if warned := strings.Contains(stderr.String(), "warning: ignoring "+filepath.Join(path, "metadata.json")) && strings.Count(stderr.String(), "\n") == 1; warned == tc.want || tc.want && stderr.Len() != 0 {
				t.Errorf("stderr = %q; want one warning line: %v", stderr.String(), !tc.want)
			}
		})
	}
	if err := os.Remove(filepath.Join(path, "metadata.json")); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	img, err := openImage(context.Background(), nil, path, false, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if img.header.Revision != "" || img.header.Tag != "" {
		t.Errorf("without metadata.json: revision %q and tag %q", img.header.Revision, img.header.Tag)
	}
	if stderr.Len() != 0 {
		t.Errorf("without metadata.json: stderr = %q", stderr.String())
	}
}

func TestImageContractNeedsSchemas(t *testing.T) {
	dir := t.TempDir()
	if _, err := imageContract(nil, dir); err == nil || !strings.Contains(err.Error(), dir+" has no schemas/") {
		t.Errorf("err = %v", err)
	}
}

// An image's size is shown in MiB below 1 GiB and in GiB from there on.
func TestBinarySize(t *testing.T) {
	for n, want := range map[uint64]string{0: "0.0 MiB", 312 << 20: "312.0 MiB", 1536 << 20: "1.5 GiB", 1<<30 - 1: "1024.0 MiB"} {
		if got := binarySize(n); got != want {
			t.Errorf("binarySize(%d) = %q, want %q", n, got, want)
		}
	}
}

// Sending prints one line for each tenth that is passed, but none for the last.
func TestTenths(t *testing.T) {
	var lines []string
	progress := tenths(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }, "w1", 100<<20)
	for _, sent := range []uint64{5 << 20, 10 << 20, 11 << 20, 35 << 20, 99 << 20, 100 << 20} {
		progress(sent)
	}
	want := []string{"w1: sent 10%, 10.0 MiB of 100.0 MiB", "w1: sent 30%, 35.0 MiB of 100.0 MiB", "w1: sent 90%, 99.0 MiB of 100.0 MiB"}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}
