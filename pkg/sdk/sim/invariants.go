package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// The built-in invariants. A scenario can turn them off by name in Disable.
const (
	// Progress requires that a run changes something at least once per Stall, unless it has ended
	// or is Paused. A change is a new state of its record, a change on a node, or a new kind of
	// line in its trail. A run that breaks this is stopped.
	Progress = "progress"
	// Terminates requires that every run ends or stops as Paused within Horizon of its start. A run
	// that breaks this is stopped.
	Terminates = "terminates"
	// Deadlock requires that the simulation never blocks with nothing left to wake it.
	Deadlock = "deadlock"
	// MaxUnavailable requires that all nodes a run has taken at the same time belong to one wave. A
	// node is taken from the first action of its hold until it is up again (Holding, Activating or
	// Rebooting).
	//
	// A node that is up and only waits for its release does not count. A resume releases the nodes
	// it finished once more, and the nodes answer that from their recorded results.
	MaxUnavailable = "maxUnavailable"
	// DeadExecutors requires that no request from an executor reaches a node after the executor's
	// crash.
	DeadExecutors = "deadExecutors"
	// NoOrphanHolds is checked once every run ended. It concerns nodes with an activated image that
	// did not boot, with an open config trial, or held according to the model's HoldState. Each
	// must be listed in a run's record, either in its nodes as started but not Done, or in what the
	// run left Open.
	NoOrphanHolds = "noOrphanHolds"
	// Fences requires that the fence generations of the side effects a node accepts never decrease.
	// After a newer fence, no side effect with an older one may be accepted.
	Fences = "fences"
)

var builtins = []string{Progress, Terminates, Deadlock, MaxUnavailable, DeadExecutors, NoOrphanHolds, Fences}

// Defaults for a scenario's Stall and Horizon.
const (
	DefaultStall   = time.Hour
	DefaultHorizon = 48 * time.Hour
)

// broke reports that a built-in invariant broke, unless the scenario disables it.
func (rt *runtime) broke(name, format string, args ...any) {
	if _, off := rt.sc.Disable[name]; off {
		return
	}
	rt.problem("invariant %s: %s", name, fmt.Sprintf(format, args...))
}

// runWatch is what the progress watchdog tracks about a run.
type runWatch struct {
	mu    sync.Mutex
	last  time.Time
	state engine.RunState
	// kinds are the kinds of lines in the trail so far. Lines that differ only in digits are of one
	// kind.
	kinds map[string]bool
	line  string
}

// touch records that the run changed something.
func (w *runWatch) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = time.Now()
}

var digits = regexp.MustCompile(`[0-9]+`)

// said records a line of the run's trail. A line of a new kind counts as a change.
func (w *runWatch) said(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.line = line
	if kind := digits.ReplaceAllString(line, "#"); !w.kinds[kind] {
		w.kinds[kind] = true
		w.last = time.Now()
	}
}

// watchRun checks that run r changes something every Stall, and ends within Horizon of start. It
// cancels a run that breaks either. It returns when done is closed.
func (rt *runtime) watchRun(r Run, w *runWatch, start time.Time, cancel context.CancelFunc, done <-chan struct{}) {
	stall, horizon := orDefault(rt.sc.Stall, DefaultStall), orDefault(rt.sc.Horizon, DefaultHorizon)
	for {
		w.mu.Lock()
		next := min(w.last.Add(stall).Sub(start), horizon)
		w.mu.Unlock()
		timer := time.NewTimer(time.Until(start.Add(next)))
		select {
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
		}
		now := time.Now()
		w.mu.Lock()
		last, state, line := w.last, w.state, w.line
		if state == engine.Paused {
			// A paused run waits for health, which is not a stall.
			w.last = now
		}
		w.mu.Unlock()
		switch {
		case now.Sub(start) >= horizon:
			rt.broke(Terminates, "run %s did not end within %v of its start", r.Name, horizon)
			cancel()
			return
		case state != engine.Paused && now.Sub(last) >= stall:
			rt.broke(Progress, "run %s changed nothing for %v, since +%v; its last line: %q", r.Name, stall, last.Sub(epoch), line)
			if _, off := rt.sc.Disable[Progress]; !off {
				cancel()
				return
			}
			// Progress is disabled, so look again after another Stall.
			w.touch()
		}
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// same reports whether two records are equal. It ignores the time of the save and the summary of
// the trail, which change with every line.
func same(a, b *engine.Record) bool {
	if a == nil || b == nil {
		return a == b
	}
	strip := func(r *engine.Record) []byte {
		c := *r
		c.Updated, c.Trail = time.Time{}, engine.TrailSummary{}
		data, _ := json.Marshal(c)
		return data
	}
	return bytes.Equal(strip(a), strip(b))
}

// taken checks MaxUnavailable for a saved record.
func (rt *runtime) taken(run string, rec *engine.Record) {
	for _, st := range rec.Plan {
		waves := map[int]bool{}
		var nodes []string
		for k, wave := range st.Waves {
			for _, name := range wave {
				n := st.Nodes[name]
				if n != nil && (n.State == engine.Holding || n.State == engine.Activating || n.State == engine.Rebooting) {
					waves[k+1] = true
					nodes = append(nodes, name)
				}
			}
		}
		if len(waves) > 1 {
			rt.broke(MaxUnavailable, "run %s has taken %s at once, of waves %v of stage %s, at +%v", run, strings.Join(nodes, ", "), sortedKeys(waves), st.Stage, time.Since(epoch))
		}
	}
}

func sortedKeys(m map[int]bool) []int {
	var ks []int
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// fenced checks Fences for an event of cluster. The caller must hold the cluster's lock.
func (rt *runtime) fenced(cluster string, e simnode.Event) {
	if e.Fence == 0 {
		return
	}
	rt.mu.Lock()
	key := [2]string{cluster, e.Node}
	last := rt.fences[key]
	rt.fences[key] = max(last, e.Fence)
	rt.mu.Unlock()
	if e.Fence < last {
		rt.broke(Fences, "%s accepted %q of executor %s with fence generation %d, after one of generation %d", e.Node, e, e.Executor, e.Fence, last)
	}
}

// dead checks DeadExecutors for an event of cluster. The caller must hold the cluster's lock.
func (rt *runtime) dead(cluster string, e simnode.Event) {
	rt.mu.Lock()
	key := [2]string{cluster, e.Executor}
	switch {
	case e.Kind == simnode.KindCrash:
		rt.crashed[key] = true
		rt.mu.Unlock()
	case e.Kind == simnode.KindRequest && rt.crashed[key]:
		rt.mu.Unlock()
		rt.broke(DeadExecutors, "%s reached %s from executor %s after its crash", e.Procedure, e.Node, e.Executor)
	default:
		rt.mu.Unlock()
	}
}

// orphans checks NoOrphanHolds. Call it once every run ended.
func (rt *runtime) orphans() {
	rt.mu.Lock()
	records := map[string][]*engine.Record{}
	for _, r := range rt.sc.runs() {
		if rec := rt.res.records[r.Name]; rec != nil {
			records[r.Cluster] = append(records[r.Cluster], rec)
		}
	}
	rt.mu.Unlock()
	for _, c := range rt.sc.Clusters {
		cl := rt.clusters[c.Name]
		unlock := cl.Lock()
		for _, name := range slices.Sorted(maps.Keys(cl.Nodes)) {
			n := cl.Nodes[name]
			var why []string
			if n.Active {
				why = append(why, "an activated image that did not boot")
			}
			if n.Trial() {
				why = append(why, "an open config trial")
			}
			if rt.w.model != nil && rt.w.model.m.HoldState != "" {
				held, err := rt.w.model.holds("model.holdState", rt.vars(c.Name, name, "", nil))
				if err != nil {
					rt.problem("%v, on %s", err, name)
				} else if held {
					why = append(why, "a hold the model's holdState sees")
				}
			}
			if len(why) > 0 && !named(records[c.Name], name) {
				rt.broke(NoOrphanHolds, "%s is left with %s, and no run's record names it", name, strings.Join(why, " and "))
			}
		}
		unlock()
	}
}

// named reports whether one of the records lists node, either in its nodes as started but not
// Done, or in Open.
func named(records []*engine.Record, node string) bool {
	for _, rec := range records {
		for _, st := range rec.Plan {
			if n := st.Nodes[node]; n != nil && n.State != engine.Done && n.State != engine.Pending && n.State != "" {
				return true
			}
		}
		if slices.ContainsFunc(rec.Open, func(o string) bool { return strings.HasPrefix(o, node+":") || strings.Contains(o, " "+node) }) {
			return true
		}
	}
	return false
}

// bubble runs f in a synctest bubble of t. If the bubble deadlocks, it returns an error with the
// stacks of the goroutines that run the engine or the simulation.
func bubble(t *testing.T, f func(t *testing.T)) (err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if msg := fmt.Sprint(p); strings.HasPrefix(msg, "deadlock") {
			err = fmt.Errorf("%s:\n%s", msg, stacks())
			return
		}
		panic(p)
	}()
	synctest.Test(t, f)
	return nil
}

// stacks returns the stacks of the goroutines that have a frame of the engine or the simulated
// nodes, reduced to those frames.
func stacks() string {
	buf := make([]byte, 1<<20)
	buf = buf[:goruntime.Stack(buf, true)]
	var out []string
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		lines := strings.Split(g, "\n")
		var keep []string
		for i := 1; i+1 < len(lines); i += 2 {
			if strings.Contains(lines[i], "pkg/sdk/engine") || strings.Contains(lines[i], "pkg/sdk/simnode") {
				keep = append(keep, "  "+lines[i], "  "+lines[i+1])
			}
		}
		if len(keep) > 0 {
			out = append(out, lines[0]+"\n"+strings.Join(keep, "\n"))
		}
	}
	return strings.Join(out, "\n")
}
