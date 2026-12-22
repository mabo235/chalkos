package sim

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// invariantOf returns the invariant that a problem is about. For "invariant progress: ..." it is
// "invariant progress", and for "invariant quorum of cluster lab broke ..." it is "invariant
// quorum". For any other problem, it returns the problem itself.
func invariantOf(problem string) string {
	rest, ok := strings.CutPrefix(problem, "invariant ")
	if !ok {
		return problem
	}
	end := len(rest)
	for _, sep := range []string{":", " of cluster "} {
		if i := strings.Index(rest, sep); i >= 0 && i < end {
			end = i
		}
	}
	return "invariant " + rest[:end]
}

// Shrink reduces a failing seed of an exploration to a small scenario. It reruns the seed with
// fewer of the faults that fired (delta debugging), and then with fewer nodes in the groups. It
// keeps each step in which the invariant that broke first still breaks.
//
// Shrink returns the smaller scenario and the problems of its run. The scenario is an exploration
// of only this seed, whose explore.only lists the faults that may fire. If the seed does not fail,
// the last result is false.
func Shrink(t *testing.T, sc Scenario, seed uint64) (Scenario, []string, bool) {
	t.Helper()
	spec := ExploreSpec{}
	if sc.Explore != nil {
		spec = *sc.Explore
	}
	sc.Expect, sc.Golden = nil, ""
	run := func(sc Scenario, only []string) (*Result, []string) {
		s := spec
		s.Only = only
		return simulateWith(t, sc, simOptions{seed: seed, explore: &s})
	}
	r, problems := run(sc, nil)
	if len(problems) == 0 {
		return sc, nil, false
	}
	target := invariantOf(problems[0])
	breaks := func(sc Scenario, only []string) bool {
		_, ps := run(sc, nonNil(only))
		return slices.ContainsFunc(ps, func(p string) bool { return invariantOf(p) == target })
	}
	keys := ddmin(r.faultKeys, func(keys []string) bool { return breaks(sc, keys) })
	for i := range sc.Clusters {
		for j := range sc.Clusters[i].Nodes {
			g := sc.Clusters[i].Nodes[j].Group
			for g != nil && g.Count > 1 {
				smaller := shrunkGroup(sc, i, j, g.Count-1)
				if !breaks(smaller, keys) {
					break
				}
				sc, g = smaller, smaller.Clusters[i].Nodes[j].Group
			}
		}
	}
	spec.Only, spec.Seeds, spec.Schedules = nonNil(keys), fmt.Sprint(seed), 0
	sc.Explore = &spec
	_, problems = run(sc, spec.Only)
	return sc, problems, true
}

// shrunkGroup returns sc with count nodes in group j of cluster i.
func shrunkGroup(sc Scenario, i, j, count int) Scenario {
	sc.Clusters = slices.Clone(sc.Clusters)
	sc.Clusters[i].Nodes = slices.Clone(sc.Clusters[i].Nodes)
	g := *sc.Clusters[i].Nodes[j].Group
	g.Count = count
	sc.Clusters[i].Nodes[j].Group = &g
	return sc
}

// ddmin reduces keys to a small subset for which fails is still true, by delta debugging. It
// removes chunks of keys as long as the rest still fails, and halves the chunks down to single
// keys.
func ddmin(keys []string, fails func([]string) bool) []string {
	n := 2
	for len(keys) >= 2 {
		chunk := (len(keys) + n - 1) / n
		reduced := false
		for i := 0; i < len(keys); i += chunk {
			rest := slices.Concat(keys[:i], keys[min(i+chunk, len(keys)):])
			if fails(rest) {
				keys, n, reduced = rest, max(n-1, 2), true
				break
			}
		}
		if !reduced {
			if n >= len(keys) {
				break
			}
			n = min(n*2, len(keys))
		}
	}
	if len(keys) == 1 && fails(nil) {
		return nil
	}
	return keys
}

// WriteScenario writes sc to path as YAML, with its paths relative to path's directory.
func WriteScenario(path string, sc Scenario) error {
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return err
	}
	rel := func(p *string) {
		if *p == "" {
			return
		}
		if abs, err := filepath.Abs(*p); err == nil {
			if r, err := filepath.Rel(dir, abs); err == nil {
				*p = r
			}
		}
	}
	sc.APIVersion, sc.Kind = APIVersion, Kind
	sc.Clusters = slices.Clone(sc.Clusters)
	sc.Images = slices.Clone(sc.Images)
	rel(&sc.Bundle)
	rel(&sc.Golden)
	rel(&sc.ModelFile)
	for i := range sc.Images {
		rel(&sc.Images[i].Bundle)
	}
	for i := range sc.Clusters {
		c := &sc.Clusters[i]
		rel(&c.Config)
		c.Nodes = slices.Clone(c.Nodes)
		for j := range c.Nodes {
			rel(&c.Nodes[j].Config)
			rel(&c.Nodes[j].Running)
		}
	}
	data, err := yaml.Marshal(sc)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// savedStep reports whether e is a save of a run that changed the state or step of a node.
func savedStep(e simnode.Event) bool {
	return e.Kind == KindRun && strings.HasPrefix(e.Detail, "saved ")
}

// ResumeAfter lists the waits between a crash and the resume for CrashSweep.
func ResumeAfter(d ...time.Duration) []time.Duration { return d }

// CrashSweep checks that a run can be resumed after a crash at any point. It first runs the
// scenario without a crash. It then runs it again for each side effect and each saved step of a
// node, and for each wait in resumeAfter, which defaults to [0s, 10m].
//
// In each of these runs, the executor crashes right after the node took the side effect, or right
// after the store saved the step and before the step's call is sent. The run is resumed after the
// wait, as "<run>~resume".
//
// Each run is a subtest. It fails if an invariant broke. check, when set, can check more. The sweep
// also fails if the record is missing or was replaced, or if the resume did not record a new
// attempt. To test an intentional takeover, script it separately with Simulate.
func CrashSweep(t *testing.T, sc Scenario, resumeAfter []time.Duration, check func(t *testing.T, r *Result)) {
	t.Helper()
	if len(resumeAfter) == 0 {
		resumeAfter = []time.Duration{0, 10 * time.Minute}
	}
	sc.Expect, sc.Golden = nil, ""
	clean, problems := simulate(t, sc)
	for _, p := range problems {
		t.Errorf("the clean run: %s", p)
	}
	runs := map[string]Run{}
	for _, r := range sc.runs() {
		runs[r.Name] = r
	}
	for _, c := range clean.clusters {
		events := clean.history[c]
		// running is the last run for which each executor recorded an event. The runs of an
		// executor never overlap, so its side effects and saves belong to this run.
		running := map[string]string{}
		for i, e := range events {
			if e.Kind == KindRun && e.Run != "" {
				running[e.Executor] = e.Run
			}
			r, ok := runs[running[e.Executor]]
			if e.Fence == 0 && !savedStep(e) || !ok || r.Cluster != c {
				continue
			}
			sel := Selector{Kind: e.Kind, Node: e.Node}
			switch e.Kind {
			case simnode.KindHook:
				sel.Hook = e.Hook
			case KindRun:
				sel.Run, sel.RunEvent = e.Run, e.Detail
			}
			for _, prior := range events[:i+1] {
				if sel.Matches(prior) {
					sel.Nth++
				}
			}
			for _, wait := range resumeAfter {
				name := fmt.Sprintf("crash-at/%s/resume-%v", sel.String(), wait)
				t.Run(name, func(t *testing.T) {
					res, problems := sweepCrash(t, sc, r, sel, wait)
					for _, p := range problems {
						t.Error(p)
					}
					if check != nil {
						check(t, res)
					}
				})
			}
		}
	}
}

func sweepCrash(t *testing.T, sc Scenario, r Run, sel Selector, wait time.Duration) (*Result, []string) {
	s := sc
	s.Runs = slices.Clone(sc.Runs)
	for k := range s.Runs {
		if s.Runs[k].Name == r.Name {
			s.Runs[k].Crash = Trigger{Event: &sel}
		}
	}
	resume := Run{Name: r.Name + "~resume", Resume: r.Name,
		At: Trigger{Event: &Selector{Kind: simnode.KindCrash, Executor: r.executor()}, Delay: wait}}
	s.Runs = append(s.Runs, resume)
	return simulateWith(t, s, simOptions{sweep: &resume})
}

// resumeProblem compares the records that the crashed executor and its resume saved themselves. A
// resume that did nothing could otherwise return another executor's completed record, even with the
// same ID and a new resume attempt.
func resumeProblem(run, resume string, before, after *engine.Record) string {
	switch {
	case before == nil || before.ID == "":
		return fmt.Sprintf("%s: no crashed record for %s", resume, run)
	case after == nil || after.ID == "":
		return fmt.Sprintf("%s: no record saved for crashed run %s", resume, before.ID)
	case after.ID != before.ID:
		return fmt.Sprintf("%s: found record %s instead of crashed record %s", resume, after.ID, before.ID)
	// Take saves a new fence before Resume appends its own attempt.
	case len(after.Resumes) <= len(before.Resumes) || after.Resumes[len(after.Resumes)-1].Fence != after.Fence:
		return fmt.Sprintf("%s: no new resume attempt for crashed record %s", resume, before.ID)
	}
	return ""
}
