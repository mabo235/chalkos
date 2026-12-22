package chalkctl

import (
	"context"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/golden"
)

// TestRootHelp checks the output of chalkctl --help. The commands are in groups for setting up and
// operating, with separate groups for each flavor.
func TestRootHelp(t *testing.T) {
	ta := newTestApp(t)
	if got := ta.execute(context.Background(), "--help"); got != 0 {
		t.Fatalf("chalkctl --help exits with %d:\n%s", got, ta.stderr.String())
	}
	golden.Check(t, "testdata/help.golden", ta.stdout.String())
}

// A mistyped command gets a suggestion from cobra.
func TestUnknownCommandSuggests(t *testing.T) {
	ta := newTestApp(t)
	if got := ta.execute(context.Background(), "stauts", "cp1"); got != 2 {
		t.Fatalf("chalkctl stauts exits with %d", got)
	}
	if want := "chalkctl: usage: unknown command \"stauts\" for \"chalkctl\"\n\nDid you mean this?\n\tstatus\n"; !strings.HasPrefix(ta.stderr.String(), want) {
		t.Errorf("chalkctl stauts prints %q, want it to start with %q", ta.stderr.String(), want)
	}
}

// The --help of the longest commands shows their usage within one screen. The rest of the
// description is only on the reference page.
func TestHelpFitsAScreen(t *testing.T) {
	for _, args := range [][]string{{"apply"}, {"config", "apply"}, {"upgrade"}, {"secureboot", "enroll"}, {"node", "reboot"}} {
		ta := newTestApp(t)
		if got := ta.execute(context.Background(), append(args, "--help")...); got != 0 {
			t.Fatalf("chalkctl %v --help exits with %d", args, got)
		}
		lines := strings.Split(ta.stdout.String(), "\n")
		usage := -1
		for i, line := range lines {
			if line == "Usage:" {
				usage = i
				break
			}
		}
		if usage < 0 || usage > 40 {
			t.Errorf("chalkctl %v --help shows Usage at line %d, want within 40:\n%s", args, usage+1, ta.stdout.String())
		}
	}
}
