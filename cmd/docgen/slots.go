package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// The slot simulator of the course's chapter on upgrades. Its reader upgrades a node from the
// image v1 to v2 and decides how each boot of v2 ends. The states below are every state the node
// can reach, with what the system disk holds in each. docgen writes them as JSON, and the page's
// script only walks them.
//
// The names of the UKIs, the entry that boots next, the image a rollback would boot and the lines
// of chalkctl status come from the packages a node runs. Two things are modelled here, because
// systemd does them on a node: systemd-boot renames a counted entry before each boot of it and
// skips an entry whose tries are used up, and systemd-bless-boot removes the counter once the
// health check passed.

const (
	slotImageID = "chalkos"
	// slotTries is the default of chalkos.upgrade.bootTries.
	slotTries = 3
)

// The stores of the two images. A root hash is 32 bytes.
var (
	slotV1 = bytes.Repeat([]byte{0x81, 0xbd, 0x02, 0xc4, 0xa9, 0xe1, 0x57, 0x3f}, 4)
	slotV2 = bytes.Repeat([]byte{0x3f, 0xa9, 0xc1, 0xe2, 0xb7, 0xd0, 0x64, 0x18}, 4)
)

type slotPhase string

const (
	// slotRunning: the node runs v1 and holds nothing else.
	slotRunning slotPhase = "running"
	// slotStaged: v2 is in the inactive slot, and its UKI has a name systemd-boot ignores.
	slotStaged slotPhase = "staged"
	// slotActive: v2's entry has all its tries and boots next.
	slotActive slotPhase = "active"
	// slotCounted: a counted boot of v2 runs and is not decided yet.
	slotCounted slotPhase = "counted"
	// slotHung: a counted boot of v2 hangs before the health check.
	slotHung slotPhase = "hung"
	// slotBlessed: a boot of v2 was found healthy.
	slotBlessed slotPhase = "blessed"
	// slotRolledBack: v2's tries are used up, and the node runs v1 again.
	slotRolledBack slotPhase = "rolled-back"
)

// slotNode is the node in one state. left and done are the counter of v2's entry while it has one.
// recorded says whether VAR holds the record of an unhealthy boot of v2.
type slotNode struct {
	phase      slotPhase
	left, done int
	recorded   bool
}

// slotEdge is one thing that can happen to the node, and what it leads to.
type slotEdge struct {
	label string
	to    slotNode
	says  string
}

func (n slotNode) id() string {
	id := string(n.phase)
	if n.phase == slotCounted || n.phase == slotHung {
		id += fmt.Sprintf("-%d-%d", n.left, n.done)
	}
	if n.recorded {
		id += "-recorded"
	}
	return id
}

// runsNew reports whether the node boots v2 in this state.
func (n slotNode) runsNew() bool {
	return n.phase == slotCounted || n.phase == slotHung || n.phase == slotBlessed
}

// newFile is the name of v2's UKI on the ESP, or "" while the node has none.
func (n slotNode) newFile() string {
	switch n.phase {
	case slotStaged:
		return esp.StagedName(slotImageID, 2)
	case slotActive:
		return esp.CountedEntryName(slotImageID, 2, slotTries)
	case slotCounted, slotHung:
		return counted(n.left, n.done)
	case slotBlessed:
		return esp.EntryName(slotImageID, 2)
	case slotRolledBack:
		return counted(0, slotTries)
	}
	return ""
}

// counted is the name systemd-boot gives v2's entry once it has taken done of its tries.
func counted(left, done int) string {
	return fmt.Sprintf("%s_%d+%d-%d.efi", slotImageID, 2, left, done)
}

// files lists /EFI/Linux in name order.
func (n slotNode) files() []string {
	old := esp.EntryName(slotImageID, 1)
	switch file := n.newFile(); {
	case file == "":
		return []string{old}
	case file < old:
		return []string{file, old}
	default:
		return []string{old, file}
	}
}

// entries lists the UKIs as esp.Entries reads them from the ESP: the staged UKI is none of them.
func (n slotNode) entries() []esp.Entry {
	old := esp.EntryName(slotImageID, 1)
	entries := []esp.Entry{{
		File: old, ID: old, TriesLeft: -1, TriesDone: -1,
		Readable: true, ImageID: slotImageID, RootHash: slotV1, Generation: 1,
	}}
	e := esp.Entry{
		File: n.newFile(), ID: esp.EntryName(slotImageID, 2), TriesLeft: -1, TriesDone: -1,
		Readable: true, ImageID: slotImageID, RootHash: slotV2, Generation: 2,
	}
	switch n.phase {
	case slotRunning, slotStaged:
		return entries
	case slotActive:
		e.TriesLeft, e.TriesDone = slotTries, 0
	case slotCounted, slotHung:
		e.TriesLeft, e.TriesDone = n.left, n.done
	case slotRolledBack:
		e.TriesLeft, e.TriesDone = 0, slotTries
	}
	return append(entries, e)
}

// booted is the entry the node booted.
func (n slotNode) booted() esp.Entry {
	entries := n.entries()
	if n.runsNew() {
		return entries[1]
	}
	return entries[0]
}

// reboot is the node after its next boot started. systemd-boot boots v2's entry while it has
// tries left and counts the try, and boots v1's entry otherwise.
func (n slotNode) reboot() slotNode {
	left, done := n.left, n.done
	if n.phase == slotActive {
		left, done = slotTries, 0
	}
	if left == 0 {
		return slotNode{phase: slotRolledBack, recorded: n.recorded}
	}
	return slotNode{phase: slotCounted, left: left - 1, done: done + 1, recorded: n.recorded}
}

func (n slotNode) actions() []slotEdge {
	switch n.phase {
	case slotRunning:
		return []slotEdge{{"Stage v2", slotNode{phase: slotStaged}, "chalkd retired slot B, wrote the store of v2 into it and verified it against the root hash. Then v2's own checker accepted the node's config, and chalkd kept it as v2's config slot. The UKI of v2 has a name that systemd-boot ignores, so the node still boots v1."}}
	case slotStaged:
		return []slotEdge{
			{"Activate v2", slotNode{phase: slotActive}, fmt.Sprintf("chalkd checked the staged UKI again and renamed it. The name now carries %d tries and the highest generation on the ESP, so systemd-boot boots it next.", slotTries)},
			{"Reboot the node", n, "The node booted v1 again. systemd-boot ignores the staged UKI, so v2 stays staged across the reboot."},
		}
	case slotActive:
		to := n.reboot()
		return []slotEdge{{"Reboot the node", to, fmt.Sprintf("systemd-boot renamed the entry to count the try, and booted it: %d tries are left. v2 runs with its own config slot, and chalkos-health.service decides whether this boot is good.", to.left)}}
	case slotCounted:
		unhealthy := n.reboot()
		unhealthy.recorded = true
		says := fmt.Sprintf("The health timeout passed. chalkd recorded the boot's last journal lines on VAR and rebooted the node. systemd-boot took the next try: %d are left.", unhealthy.left)
		if unhealthy.phase == slotRolledBack {
			says = "The health timeout passed on the last try. chalkd recorded the boot's last journal lines on VAR and rebooted the node. systemd-boot passed over the used-up entry and booted v1, whose slot and UKI the upgrade never touched. v1 runs the config it ran before."
		}
		return []slotEdge{
			{"The boot becomes healthy", slotNode{phase: slotBlessed}, "The health check passed, so systemd-bless-boot renamed the entry to a name without a counter. The node keeps v2 from now on. Slot A still holds v1, and chalkctl upgrade --rollback boots it on request."},
			{"The boot stays unhealthy", unhealthy, says},
			{"The boot hangs", slotNode{phase: slotHung, left: n.left, done: n.done, recorded: n.recorded}, "The boot hangs before the health check runs, so nothing decides it and nothing reboots the node. It stays in this boot until someone resets it."},
		}
	case slotHung:
		to := n.reboot()
		says := fmt.Sprintf("The reset started a new boot. systemd-boot took the next try: %d are left. The hung boot left no record, because the health check never ran.", to.left)
		if to.phase == slotRolledBack {
			says = "The reset started a new boot. The entry's tries were used up, so systemd-boot passed over it and booted v1, whose slot and UKI the upgrade never touched. The hung boot left no record, because the health check never ran."
		}
		return []slotEdge{{"Reset the machine", to, says}}
	}
	return nil
}

func (n slotNode) title() string {
	switch n.phase {
	case slotStaged:
		return "v2 is staged"
	case slotActive:
		return "v2 boots next"
	case slotCounted:
		return fmt.Sprintf("Counted boot of v2, try %d of %d", n.done, slotTries)
	case slotHung:
		return fmt.Sprintf("Try %d of %d hangs", n.done, slotTries)
	case slotBlessed:
		return "v2 is blessed"
	case slotRolledBack:
		return "Rolled back to v1"
	}
	return "The node runs v1"
}

// status is what chalkctl status says of the node's boot, built as chalkd builds it from the ESP.
// A node whose boot hangs does not answer.
func (n slotNode) status() string {
	if n.phase == slotHung {
		return ""
	}
	image := func(e esp.Entry) *nodev1.BootImage {
		tag := "v1"
		if bytes.Equal(e.RootHash, slotV2) {
			tag = "v2"
		}
		return &nodev1.BootImage{RootHash: e.RootHash, Generation: e.Generation, Tag: tag}
	}
	entries, booted := n.entries(), n.booted()
	st := &nodev1.BootStatus{Running: image(booted), Entry: booted.File, Blessed: booted.TriesLeft < 0}
	for _, e := range entries {
		if e.ID != booted.ID && e.Bad() {
			st.Failed = image(e)
		}
	}
	if e, ok := esp.StagedEntry(entries, slotImageID, booted); ok {
		st.Staged, st.StagedState = image(e), nodev1.SlotState_SLOT_STATE_ACTIVE
	} else if n.phase == slotStaged {
		st.Staged, st.StagedState = &nodev1.BootImage{RootHash: slotV2, Generation: 2, Tag: "v2"}, nodev1.SlotState_SLOT_STATE_STAGED
	}
	if prev, ok := upgrade.Previous(entries, slotImageID, booted, booted.RootHash); ok && st.Staged == nil {
		st.Previous = image(prev)
	}
	return strings.Join(statusview.BootLines(st), "\n")
}

// The states of a simulator as the page's script reads them. Set, Text and Lit name the parts and
// labels of the simulator's figure, which for the slots is the system disk,
// docs/how-it-works/course/figures/disk.svg.
type simGraph struct {
	Start  string              `json:"start"`
	States map[string]simState `json:"states"`
}

type simState struct {
	Title   string            `json:"title"`
	Says    string            `json:"says,omitempty"`
	Status  string            `json:"status,omitempty"`
	Lit     []string          `json:"lit"`
	Set     map[string]string `json:"set"`
	Text    map[string]string `json:"text"`
	Actions []simAction       `json:"actions"`
}

type simAction struct {
	Label string `json:"label"`
	To    string `json:"to"`
	Says  string `json:"says"`
}

// view is the disk in the node's state.
func (n slotNode) view() simState {
	s := simState{
		Title:  n.title(),
		Status: n.status(),
		Lit:    []string{},
		Set: map[string]string{
			"entry-1": "blessed", "entry-2": "absent",
			"slot-a": "active", "slot-b": "empty",
			"config-1": "active", "config-2": "absent",
			"record": "absent",
		},
		Text: map[string]string{
			"entry-1":       esp.EntryName(slotImageID, 1),
			"entry-1-note":  "boots v1; booted",
			"slot-a":        "store of v1",
			"slot-a-note":   "running; read-only on dm-verity",
			"slot-b":        "empty",
			"slot-b-note":   "the inactive slot",
			"config-1-note": "applied at this boot",
		},
	}
	if n.recorded {
		s.Set["record"] = "bad"
	}
	if n.phase == slotRunning {
		return s
	}
	s.Text["entry-2"] = n.newFile()
	s.Text["slot-b"] = "store of v2"
	s.Set["config-2"] = "written"
	s.Text["config-2-note"] = "checked by v2 itself"
	if n.runsNew() {
		s.Set["slot-a"], s.Set["slot-b"] = "inactive", "active"
		s.Set["config-1"], s.Set["config-2"] = "inactive", "active"
		s.Text["entry-1-note"] = "boots v1"
		s.Text["slot-a-note"] = "the image before; never written"
		s.Text["config-1-note"] = "kept for v1"
		s.Text["config-2-note"] = "applied at this boot"
	}
	switch n.phase {
	case slotStaged:
		s.Set["entry-2"], s.Set["slot-b"] = "staged", "staged"
		s.Text["entry-2-note"] = "boots v2; systemd-boot ignores this name"
		s.Text["slot-b-note"] = "staged; verified by its root hash"
		s.Lit = []string{"entry-2", "slot-b", "config-2"}
	case slotActive:
		s.Set["entry-2"], s.Set["slot-b"] = "trial", "staged"
		s.Text["entry-2-note"] = fmt.Sprintf("boots v2; %d tries left; boots next", slotTries)
		s.Text["slot-b-note"] = "staged; boots next"
		s.Lit = []string{"entry-2"}
	case slotCounted:
		s.Set["entry-2"] = "trial"
		s.Text["entry-2-note"] = fmt.Sprintf("boots v2; booted; %d tries left", n.left)
		s.Text["slot-b-note"] = "running; not found healthy yet"
		s.Lit = []string{"entry-2", "slot-b", "config-2"}
	case slotHung:
		s.Set["entry-2"], s.Set["slot-b"] = "trial", "trial"
		s.Text["entry-2-note"] = fmt.Sprintf("boots v2; this boot hangs; %d tries left", n.left)
		s.Text["slot-b-note"] = "booting; the boot hangs"
		s.Lit = []string{"entry-2", "slot-b"}
	case slotBlessed:
		s.Set["entry-2"] = "blessed"
		s.Text["entry-2-note"] = "boots v2; booted"
		s.Text["slot-b-note"] = "running; read-only on dm-verity"
		s.Text["slot-a-note"] = "kept; a rollback boots it"
		s.Text["config-1-note"] = "kept for a rollback"
		s.Lit = []string{"entry-2", "slot-b"}
	case slotRolledBack:
		s.Set["entry-2"], s.Set["slot-b"] = "bad", "bad"
		s.Text["entry-2-note"] = "boots v2; tries used up; passed over"
		s.Text["slot-b-note"] = "never found healthy"
		s.Text["config-2-note"] = "kept until the next upgrade"
		s.Lit = []string{"entry-1", "entry-2", "slot-a"}
		if n.recorded {
			s.Lit = append(s.Lit, "record")
		}
	}
	return s
}

// slotGraphOf returns every state the node reaches from the start.
func slotGraphOf() simGraph {
	start := slotNode{phase: slotRunning}
	g := simGraph{Start: start.id(), States: map[string]simState{}}
	for todo := []slotNode{start}; len(todo) > 0; todo = todo[1:] {
		n := todo[0]
		if _, ok := g.States[n.id()]; ok {
			continue
		}
		s := n.view()
		s.Actions = []simAction{}
		for _, a := range n.actions() {
			s.Actions = append(s.Actions, simAction{Label: a.label, To: a.to.id(), Says: a.says})
			todo = append(todo, a.to)
		}
		g.States[n.id()] = s
	}
	s := g.States[g.Start]
	s.Says = "The node runs v1 from slot A. Slot B is empty, and the ESP holds the one entry that boots v1."
	g.States[g.Start] = s
	return g
}

// writeSlots writes the slot simulator's states to out as JSON.
func writeSlots(out string) error {
	return writeSim(out, slotGraphOf())
}

// writeSim writes a simulator's states to out as JSON.
func writeSim(out string, g simGraph) error {
	data, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	return os.WriteFile(out, append(data, '\n'), 0o644)
}
