// Package chalkdtest has fixtures for tests that run chalkd's server, such as an image's effects.
// It does not import chalkd, so chalkd's own tests can use it too.
package chalkdtest

import (
	"encoding/json"
	"os"
	"testing"
)

// effectsFixture is the path of a test image's effects.json. go test runs in the package's own
// directory, so the path only works for packages two directories below the repository root, such as
// pkg/chalkd or pkg/chalkctl. It cannot be derived from this source file's path, because builds
// with -trimpath, such as Nix's, do not record that.
const effectsFixture = "../../test/fixtures/kinds/effects.json"

// Effects returns the test image's effects by name.
func Effects(t testing.TB) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(effectsFixture)
	if err != nil {
		t.Fatal(err)
	}
	var defs map[string]json.RawMessage
	if err := json.Unmarshal(data, &defs); err != nil {
		t.Fatal(err)
	}
	return defs
}
