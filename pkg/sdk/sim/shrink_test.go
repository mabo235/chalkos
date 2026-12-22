package sim

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// ddmin keeps exactly the keys that are needed for the failure.
func TestDdmin(t *testing.T) {
	keys := strings.Split("a b c d e f g h", " ")
	got := ddmin(keys, func(k []string) bool { return slices.Contains(k, "c") && slices.Contains(k, "f") })
	if !slices.Equal(got, []string{"c", "f"}) {
		t.Errorf("ddmin kept %q, want c and f", got)
	}
}

// The model breaks once a node is down. Its exploration shrinks to a single fault that takes down
// one node of the group. The smaller scenario still breaks in the same way after it was written and
// loaded again.
func TestShrink(t *testing.T) {
	sc, err := Load(filepath.Join("testdata", "explore.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := *sc.Model
	m.Invariants = append(slices.Clone(m.Invariants), Invariant{Name: "never down", Always: "!nodes.exists(n, n.faulted)"})
	sc.Model = &m
	sc.Explore.Faults = FaultRates{Down: Rate{Rate: 0.2, Lasting: []time.Duration{time.Minute}}, HookRetry: 0.3}
	var shrunk Scenario
	var problems []string
	ok := false
	for seed := uint64(1); !ok && seed <= 20; seed++ {
		shrunk, problems, ok = Shrink(t, sc, seed)
	}
	if !ok {
		t.Fatal("no seed of 1-20 failed")
	}
	if only := shrunk.Explore.Only; len(only) != 1 || !strings.HasPrefix(only[0], "minute/") {
		t.Errorf("shrunk to faults %q, want one node down", only)
	}
	// The group must still include the node that goes down, which is db-N in the key
	// minute/M/db-N/down.
	if g, only := shrunk.Clusters[0].Nodes[0].Group, shrunk.Explore.Only; len(only) == 1 && !strings.Contains(only[0], fmt.Sprintf("/db-%d/", g.Count)) {
		t.Errorf("shrunk to %d nodes for %q", g.Count, only)
	}
	if len(problems) == 0 || invariantOf(problems[0]) != "invariant never down" {
		t.Errorf("the shrunk scenario's problems %q", problems)
	}

	path := filepath.Join(t.TempDir(), "failures", "explore-5.yaml")
	if err := WriteScenario(path, shrunk); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	again.Model = &m
	if err := again.Validate(); err != nil {
		t.Fatal(err)
	}
	seeds, _ := ParseSeeds(again.Explore.Seeds)
	if _, ps := simulateWith(t, again, simOptions{seed: seeds[0], explore: again.Explore}); !slices.Equal(ps, problems) {
		t.Errorf("the written scenario breaks with %q, want %q", ps, problems)
	}
}

// A crash sweep of an upgrade crashes the executor after each side effect, and after each saved
// step before its call is sent. Every resume succeeds, and reboots and releases each node once.
func TestCrashSweep(t *testing.T) {
	sc := lab(t)
	runs, saves := 0, 0
	CrashSweep(t, sc, ResumeAfter(0), func(t *testing.T, r *Result) {
		runs++
		if strings.Contains(t.Name(), "saved") {
			saves++
		}
		r.Expect(t, RunEnds("upgrade~resume", engine.Succeeded), Rebooted("db-1", "db-2", "db-3"), Released("db-1", "db-2", "db-3"))
		for _, node := range []string{"db-1", "db-2", "db-3"} {
			if n := count(t, r.Events("lab"), "reboot "+node); n != 1 {
				t.Errorf("%s rebooted %d times", node, n)
			}
		}
	})
	if runs < 40 || saves < 20 {
		t.Errorf("the sweep ran %d crashes, %d of them at a save, want one per side effect and save", runs, saves)
	}
}

// A crash sweep of a disruption, both with an infrastructure that reboots the node and with one
// that keeps its boot. Every resume succeeds and releases the node. The infrastructure interrupts
// the node at most once, and the engine never reboots it.
func TestCrashSweepDisruption(t *testing.T) {
	for _, h := range []HandOver{{Do: HandOverReboot, For: 3 * time.Minute}, {Do: HandOverKeep, For: time.Minute}} {
		t.Run(string(h.Do), func(t *testing.T) {
			CrashSweep(t, disruption(t, h), ResumeAfter(0, 10*time.Minute), func(t *testing.T, r *Result) {
				r.Expect(t, RunEnds("d~resume", engine.Succeeded), Released("db-1"))
				if in, ex := interrupted(r.Events("lab")); in > 1 || ex != 0 {
					t.Errorf("%d interrupted reboots, %d of the engine's", in, ex)
				}
			})
		})
	}
}

// A crash sweep of a reboot. Every resume succeeds, and reboots and releases the node once.
func TestCrashSweepReboot(t *testing.T) {
	sc := lab(t)
	sc.Runs = []Run{{Name: "reboot", Cluster: "lab", Kind: engine.KindReboot, Nodes: []string{"db-1"}}}
	CrashSweep(t, sc, ResumeAfter(0), func(t *testing.T, r *Result) {
		r.Expect(t, RunEnds("reboot~resume", engine.Succeeded), Rebooted("db-1"), Released("db-1"))
		if n := count(t, r.Events("lab"), "reboot db-1"); n != 1 {
			t.Errorf("db-1 rebooted %d times", n)
		}
	})
}

// Two reboots share an executor, and the second starts long after the first ended. The sweep
// crashes each at its own side effects and saves, and resumes the run that crashed.
func TestCrashSweepSharedExecutor(t *testing.T) {
	sc := lab(t)
	sc.Hooks, sc.Health = nil, nil
	sc.Runs = []Run{
		{Name: "first", Cluster: "lab", Kind: engine.KindReboot, Executor: "ops", Nodes: []string{"db-1"}},
		{Name: "second", Cluster: "lab", Kind: engine.KindReboot, Executor: "ops", Nodes: []string{"db-3"}, At: Trigger{At: 2 * time.Hour}},
	}
	seconds := 0
	CrashSweep(t, sc, ResumeAfter(0), func(t *testing.T, r *Result) {
		crashed := "first"
		if strings.Contains(t.Name(), "db-3") {
			crashed = "second"
			seconds++
		}
		if n := count(t, r.Events("lab"), "crash ops"); n != 1 {
			t.Errorf("ops crashed %d times", n)
		}
		r.Expect(t, RunEnds(crashed+"~resume", engine.Succeeded))
	})
	if seconds == 0 {
		t.Error("the sweep never crashed the second run")
	}
}

func TestSweepCrashReplacedRecord(t *testing.T) {
	sc := lab(t)
	sc.Hooks, sc.Health = nil, nil
	sc.Runs = []Run{
		{Name: "first", Cluster: "lab", Kind: engine.KindReboot, Executor: "alice", Store: StoreShared, Nodes: []string{"db-1"}},
		{Name: "second", Cluster: "lab", Kind: engine.KindReboot, Executor: "bob", Store: StoreShared, Nodes: []string{"db-3"}, At: Trigger{At: 2 * time.Hour}},
	}
	res, problems := sweepCrash(t, sc, sc.Runs[0], *mustTrigger(t, "reboot db-1").Event, 3*time.Hour)
	res.Expect(t, RunEnds("second", engine.Succeeded))
	if len(problems) != 1 || !strings.Contains(problems[0], "first~resume") || !strings.Contains(problems[0], res.Record("first").ID) {
		t.Fatalf("want a problem naming the missed resume and crashed record, got %q", problems)
	}
}

func TestResumeProblem(t *testing.T) {
	before := &engine.Record{ID: "first", Resumes: []engine.Resumed{{}}}
	// Take saves the new fence before it raises the nodes. If raising them fails, the last attempt
	// still belongs to the resume in between.
	other := engine.RecordFence{Cluster: "lab", Generation: 2, Executor: "bob"}
	current := engine.RecordFence{Cluster: "lab", Generation: 3, Executor: "alice"}
	taken := &engine.Record{ID: "first", Fence: current, Resumes: []engine.Resumed{{}, {Fence: other}}}
	resumed := &engine.Record{ID: "first", Fence: current, Resumes: []engine.Resumed{{}, {Fence: other}, {Fence: current}}}
	for _, tc := range []struct {
		name          string
		before, after *engine.Record
		want          string
	}{
		{"missing checkpoint", nil, before, "no crashed record"},
		{"missing resume", before, nil, "no record saved"},
		{"refused", before, before, "no new resume attempt"},
		{"resumed another run", before, &engine.Record{ID: "second", Resumes: []engine.Resumed{{}, {}}}, "instead of crashed record"},
		{"fence saved but resume refused", before, taken, "no new resume attempt"},
		{"resumed again", before, resumed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resumeProblem("run", "resume", tc.before, tc.after); (tc.want == "" && got != "") || !strings.Contains(got, tc.want) {
				t.Errorf("problem %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSweepCrashAlreadyResumed(t *testing.T) {
	sc := lab(t)
	sc.Hooks, sc.Health = nil, nil
	sc.Runs = []Run{
		{Name: "first", Cluster: "lab", Kind: engine.KindReboot, Executor: "alice", Store: StoreShared, Nodes: []string{"db-1"}},
		{Name: "other", Resume: "first", Executor: "bob", At: Trigger{At: 2 * time.Hour}},
	}
	res, problems := sweepCrash(t, sc, sc.Runs[0], *mustTrigger(t, "reboot db-1").Event, 3*time.Hour)
	res.Expect(t, RunEnds("other", engine.Succeeded))
	if len(problems) != 1 || !strings.Contains(problems[0], "first~resume: no record saved") {
		t.Fatalf("expected a missed resume, got %q", problems)
	}
}
