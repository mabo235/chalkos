package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/esp"
)

// walk follows the actions with the given labels from the start and returns the node it reaches.
func walk(t *testing.T, labels ...string) slotNode {
	t.Helper()
	n := slotNode{phase: slotRunning}
	for _, label := range labels {
		i := slices.IndexFunc(n.actions(), func(a slotEdge) bool { return a.label == label })
		if i < 0 {
			t.Fatalf("%s has no action %q", n.id(), label)
		}
		n = n.actions()[i].to
	}
	return n
}

const (
	stage     = "Stage v2"
	activate  = "Activate v2"
	reboot    = "Reboot the node"
	healthy   = "The boot becomes healthy"
	unhealthy = "The boot stays unhealthy"
	hangs     = "The boot hangs"
	reset     = "Reset the machine"
)

// Three unhealthy boots use up the entry's tries, and the node runs the image before again.
func TestSlotsRollBackAfterThreeUnhealthyBoots(t *testing.T) {
	n := walk(t, stage, activate, reboot, unhealthy, unhealthy, unhealthy)
	if n.phase != slotRolledBack || !n.recorded {
		t.Fatalf("node = %+v, want rolled back with a record", n)
	}
	if got, want := n.files(), []string{"chalkos_1.efi", "chalkos_2+0-3.efi"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if got := n.booted().File; got != "chalkos_1.efi" {
		t.Errorf("booted = %s, want chalkos_1.efi", got)
	}
	status := n.status()
	if !strings.Contains(status, "booted from chalkos_1.efi") || !strings.Contains(status, "failed: rolled back to") {
		t.Errorf("status = %q, want the booted entry and the rollback", status)
	}
}

// A boot found healthy on the second try is blessed: the entry loses its counter, and the record of
// the first try goes.
func TestSlotsBlessOnSecondTry(t *testing.T) {
	n := walk(t, stage, activate, reboot, unhealthy, healthy)
	if n.phase != slotBlessed || n.recorded {
		t.Fatalf("node = %+v, want blessed without a record", n)
	}
	if got, want := n.files(), []string{"chalkos_1.efi", "chalkos_2.efi"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if status := n.status(); !strings.Contains(status, "booted from chalkos_2.efi") || !strings.Contains(status, "upgrade --rollback boots it") {
		t.Errorf("status = %q, want the new entry and the image before", status)
	}
}

// A staged image survives a reboot, which boots the running image again.
func TestSlotsStagedImageSurvivesReboot(t *testing.T) {
	n := walk(t, stage, reboot)
	if n.phase != slotStaged || n.booted().File != "chalkos_1.efi" {
		t.Fatalf("node = %+v booted from %s, want staged and booted from chalkos_1.efi", n, n.booted().File)
	}
	if got, want := n.files(), []string{".staged-chalkos_2.efi", "chalkos_1.efi"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if status := n.status(); !strings.Contains(status, "staged; node activate makes it boot next") {
		t.Errorf("status = %q, want the staged upgrade", status)
	}
}

// A boot that hangs is never decided: a reset takes the next try and leaves no record.
func TestSlotsHangUsesATry(t *testing.T) {
	first := walk(t, stage, activate, reboot)
	if got := first.booted().File; got != "chalkos_2+2-1.efi" {
		t.Fatalf("first counted boot = %s, want chalkos_2+2-1.efi", got)
	}
	n := walk(t, stage, activate, reboot, hangs, reset)
	if n.phase != slotCounted || n.recorded || n.booted().File != "chalkos_2+1-2.efi" {
		t.Errorf("node = %+v booted from %s, want a counted boot of chalkos_2+1-2.efi without a record", n, n.booted().File)
	}
	if n := walk(t, stage, activate, reboot, hangs, reset, hangs, reset, hangs, reset); n.phase != slotRolledBack || n.recorded {
		t.Errorf("after three hangs: %+v, want rolled back without a record", n)
	}
}

// The graph is closed and every state can be reached. A state without actions is an end.
func TestSlotsGraphIsClosed(t *testing.T) {
	g := slotGraphOf()
	if _, ok := g.States[g.Start]; !ok {
		t.Fatalf("the start %q is no state", g.Start)
	}
	reached := map[string]bool{g.Start: true}
	for todo := []string{g.Start}; len(todo) > 0; todo = todo[1:] {
		for _, a := range g.States[todo[0]].Actions {
			if _, ok := g.States[a.To]; !ok {
				t.Fatalf("%s: action %q leads to %q, which is no state", todo[0], a.Label, a.To)
			}
			if a.Says == "" {
				t.Errorf("%s: action %q says nothing", todo[0], a.Label)
			}
			if !reached[a.To] {
				reached[a.To] = true
				todo = append(todo, a.To)
			}
		}
	}
	ends := 0
	for id, s := range g.States {
		if !reached[id] {
			t.Errorf("state %s cannot be reached", id)
		}
		if len(s.Actions) == 0 {
			ends++
		}
	}
	if ends != 3 {
		t.Errorf("%d states have no action, want 3: blessed, and rolled back with and without a record", ends)
	}
}

// chalkos reads each state's file names as the model means them: esp.Entries finds the same
// counters, and v2's entry is bad from its last try on.
func TestSlotsNamesReadAsMeant(t *testing.T) {
	seen := map[string]bool{}
	var visit func(n slotNode)
	visit = func(n slotNode) {
		if seen[n.id()] {
			return
		}
		seen[n.id()] = true
		dir := t.TempDir()
		for _, file := range n.files() {
			writeTestFile(t, dir, filepath.Join(esp.LinuxDir, file), "")
		}
		read, err := esp.Entries(dir)
		if err != nil {
			t.Fatal(err)
		}
		model := n.entries()
		if len(read) != len(model) {
			t.Fatalf("%s: esp.Entries reads %d entries of %v, the model has %d", n.id(), len(read), n.files(), len(model))
		}
		for i, e := range read {
			m := model[i]
			if e.File != m.File || e.ID != m.ID || e.TriesLeft != m.TriesLeft || e.TriesDone != m.TriesDone {
				t.Errorf("%s: esp.Entries reads %s as ID %s with %d left and %d done, the model means ID %s with %d and %d",
					n.id(), e.File, e.ID, e.TriesLeft, e.TriesDone, m.ID, m.TriesLeft, m.TriesDone)
			}
			lastTry := (n.phase == slotCounted || n.phase == slotHung) && n.left == 0
			if e.Bad() != (m.Generation == 2 && (n.phase == slotRolledBack || lastTry)) {
				t.Errorf("%s: %s is bad = %v", n.id(), e.File, e.Bad())
			}
		}
		for _, a := range n.actions() {
			visit(a.to)
		}
	}
	visit(slotNode{phase: slotRunning})
	if len(seen) < 10 {
		t.Errorf("visited %d states, want the whole graph", len(seen))
	}
}

// docgen slots writes the graph as JSON that a page includes in a script element, so it holds no
// "<" that could end the element.
func TestWriteSlots(t *testing.T) {
	out := filepath.Join(t.TempDir(), "figures", "slots.json")
	if err := writeSlots(out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "<") {
		t.Error("the JSON holds a <")
	}
	var g simGraph
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	start := g.States[g.Start]
	if start.Says == "" || start.Status == "" || len(start.Actions) != 1 || start.Set["slot-b"] != "empty" {
		t.Errorf("start = %+v, want a description, a status, one action and an empty slot B", start)
	}
}
