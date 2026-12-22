package e2e

import (
	"path/filepath"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/lab"
	"github.com/chalkos-dev/chalkos/pkg/lab/labtest"
)

// startLab creates the lab of the fixture chalklab/<file>, whose metadata.name is name, with
// labtest.StartLab. It returns the nodes with their forwarded ports, the lab, the output of
// chalklab create and the lab's state directory.
func startLab(t *testing.T, dir, name, file string, args ...string) (map[string]*node, *lab.Lab, string, string) {
	t.Helper()
	l := labtest.StartLab(t, dir, name, filepath.Join(fixtures, "chalklab", file), args...)
	return l.Nodes, l.Lab, l.Out, l.State
}
