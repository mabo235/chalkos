// Package schematest loads fixture schemas in tests. The fixtures are embedded, so tests of other
// modules that import chalkos can use them too.
package schematest

import (
	"embed"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

//go:embed fixtures
var fixtures embed.FS

// The directories of the fixture schemas, relative to the package's fixtures directory.
const (
	// Builtin has the schemas of the built-in kinds.
	Builtin = "builtin"
	// Networkd has the schemas of networkd's Network and NetDev.
	Networkd = "networkd"
	// Image has the schema of the extension kind Demo, whose token is a secretRef.
	Image = "image/schemas"
)

// Path copies rel, a fixture file or directory, to a temporary directory and returns the path of
// the copy.
func Path(t testing.TB, rel string) string {
	t.Helper()
	src := path.Join("fixtures", filepath.ToSlash(rel))
	dst := filepath.Join(t.TempDir(), path.Base(src))
	if err := copyFixture(src, dst); err != nil {
		t.Fatal(err)
	}
	return dst
}

// copyFixture writes the fixture file or directory src to dst.
func copyFixture(src, dst string) error {
	info, err := fs.Stat(fixtures, src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		sub, err := fs.Sub(fixtures, src)
		if err != nil {
			return err
		}
		return os.CopyFS(dst, sub)
	}
	data, err := fixtures.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// Files returns the .json files of the fixture directories by name, like the schemas/ directory of
// an image.
func Files(t testing.TB, dirs ...string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, dir := range dirs {
		dir = path.Join("fixtures", dir)
		entries, err := fixtures.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			data, err := fixtures.ReadFile(path.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[e.Name()] = data
		}
	}
	return files
}

// Load compiles the schemas of the fixture directories.
func Load(t testing.TB, dirs ...string) *schema.Schemas {
	t.Helper()
	s, err := schema.LoadFiles(Files(t, dirs...))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Copy writes the schemas of the fixture directories into dst.
func Copy(t testing.TB, dst string, dirs ...string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range Files(t, dirs...) {
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
