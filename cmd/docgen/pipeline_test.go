package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/outputs"
)

// rendered stands in for an image's renderers: it writes its input, the documents an output reads,
// as the output's one file.
type rendered struct{}

func (rendered) Run(_ context.Context, p outputs.Program) ([]byte, error) {
	if !p.Write {
		return nil, nil
	}
	return nil, os.WriteFile(filepath.Join(p.Out, "rendered.json"), p.Stdin, 0o644)
}

// testPipeline returns the simulator's states for the contract and the node's file in testdata,
// which hold the kinds, the effects and the node of examples/extensions.
func testPipeline(t *testing.T) simGraph {
	t.Helper()
	g, err := pipelineGraph("testdata/pipeline/image", "testdata/pipeline/server1.yaml", rendered{})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// follow returns the state the actions with the given labels lead to from the start.
func follow(t *testing.T, g simGraph, labels ...string) simState {
	t.Helper()
	s := g.States[g.Start]
	for _, label := range labels {
		i := slices.IndexFunc(s.Actions, func(a simAction) bool { return a.Label == label })
		if i < 0 {
			t.Fatalf("the state %q has no action %q", s.Title, label)
		}
		s = g.States[s.Actions[i].To]
	}
	return s
}

// Each mistake stops at its stage: the stages before it passed, the node's slot is not written,
// and the status is the stage's own message.
func TestPipelineRefusesAtTheStage(t *testing.T) {
	g := testPipeline(t)
	for label, tc := range map[string]struct {
		refused string
		passed  []string
		status  string
	}{
		"Misspell a field": {"schemas", nil, `modle`},
		"Move the rack":    {"rules", []string{"schemas"}, "the survey found the node at rack-a/u12, not at rack-b/u03; fix the location, or survey the node again"},
		"A renderer fails": {"render", []string{"schemas", "rules", "validators"}, "output hardware: its renderer failed (exit 1)"},
	} {
		s := follow(t, g, label)
		if s.Set[tc.refused] != "refused" || !strings.Contains(s.Status, tc.status) {
			t.Errorf("%s: set = %v, status = %q; want %s refused with %q", label, s.Set, s.Status, tc.refused, tc.status)
		}
		for _, part := range tc.passed {
			if s.Set[part] != "trusted" {
				t.Errorf("%s: %s = %q, want trusted", label, part, s.Set[part])
			}
		}
		if _, written := s.Set["slot"]; written || s.Text["slot-note"] != g.States[g.Start].Text["slot-note"] {
			t.Errorf("%s: slot = %q, %q; want the config the node ran", label, s.Set["slot"], s.Text["slot-note"])
		}
		if len(s.Actions) != 0 {
			t.Errorf("%s: actions = %v, want none after a refusal", label, s.Actions)
		}
	}
}

// A delivery that passes writes the slot and restarts the unit of the output it changes. It offers
// no second delivery, because chalkctl sends nothing to a node that runs the config already.
func TestPipelineAppliesAndRestarts(t *testing.T) {
	g := testPipeline(t)
	s := follow(t, g, "Change the asset tag")
	if s.Set["slot"] != "active" || s.Text["slot-note"] == g.States[g.Start].Text["slot-note"] || s.Status != "restarted hardware-info.service" {
		t.Errorf("applied: set = %v, text = %v, status = %q", s.Set, s.Text, s.Status)
	}
	if got := s.Text["effects-note"]; got != "hardware-info (output hardware)" {
		t.Errorf("effects = %q, want the effect and what fired it", got)
	}
	if s.Text["unit-note"] != "restarted with "+strings.TrimSuffix(s.Text["slot-note"], ", written") || len(s.Actions) != 0 {
		t.Errorf("applied: unit = %q, actions = %v; want the unit on the new config and no action", s.Text["unit-note"], s.Actions)
	}
}

// A restart that fails leaves the delivery applied and the baseline kept, so the same files again
// take the effect once more.
func TestPipelineKeepsTheBaselineAfterAFailedEffect(t *testing.T) {
	g := testPipeline(t)
	start := g.States[g.Start]
	s := follow(t, g, "A restart fails")
	if s.Set["slot"] != "active" || s.Set["unit"] != "bad" || s.Set["baseline"] != "written" {
		t.Errorf("failed: set = %v, want the slot written, the unit bad and the baseline kept", s.Set)
	}
	if want := "the state of " + start.Text["slot-note"]; s.Text["baseline-note"] != want {
		t.Errorf("baseline = %q, want %q", s.Text["baseline-note"], want)
	}
	if want := "try-restart hardware-info.service: "; !strings.HasPrefix(s.Status, want) || !strings.HasSuffix(s.Status, "the delivery is applied, so restart hardware-info.service by hand once that is fixed, or deliver it again") {
		t.Errorf("status = %q, want the failed restart and what is left to do", s.Status)
	}
	again := follow(t, g, "A restart fails", pipelineAgain)
	if again.Status != "restarted hardware-info.service" || again.Set["baseline"] != "" || again.Set["unit"] != "active" {
		t.Errorf("again: set = %v, status = %q; want the unit restarted and no baseline", again.Set, again.Status)
	}
}

// Every action leads to a state and says what happened.
func TestPipelineActionsLeadOn(t *testing.T) {
	g := testPipeline(t)
	if len(g.States[g.Start].Actions) != len(pipelineCases) {
		t.Errorf("the start has %d actions, want one for each of the %d deliveries", len(g.States[g.Start].Actions), len(pipelineCases))
	}
	for id, s := range g.States {
		if s.Title == "" {
			t.Errorf("%s has no title", id)
		}
		for _, a := range s.Actions {
			if _, ok := g.States[a.To]; !ok || a.Says == "" {
				t.Errorf("%s: the action %q leads to %q and says %q", id, a.Label, a.To, a.Says)
			}
		}
	}
}
