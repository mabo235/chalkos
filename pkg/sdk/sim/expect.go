package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// Expectation is one fact that must be true of a simulation's history, records or trails. Exactly
// one of its fields is set. In a scenario it is an entry of the expect list. In Go, use the
// constructors, such as Called, Order, RunEnds and Trail.
type Expectation struct {
	// Called requires matching hook calls: exactly Times of them if Times is set, otherwise at
	// least one. NotCalled requires that there are none.
	Called    *CallExpectation `yaml:"called,omitempty" json:"called,omitempty"`
	NotCalled *CallExpectation `yaml:"notCalled,omitempty" json:"notCalled,omitempty"`
	// Order requires that events matching these selectors happened in this order. Other events may
	// come between them.
	Order []Trigger `yaml:"order,omitempty" json:"order,omitempty"`
	// Waves requires that a run planned these waves for a stage.
	Waves *WavesExpectation `yaml:"waves,omitempty" json:"waves,omitempty"`
	// Rebooted requires that exactly these nodes rebooted, in any order. NotRebooted requires that
	// none of these nodes did.
	Rebooted    []string `yaml:"rebooted,omitempty" json:"rebooted,omitempty"`
	NotRebooted []string `yaml:"notRebooted,omitempty" json:"notRebooted,omitempty"`
	// Released requires that exactly these nodes were held by a run and then released.
	Released []string `yaml:"released,omitempty" json:"released,omitempty"`
	// Run says how a run must end.
	Run *RunExpectation `yaml:"run,omitempty" json:"run,omitempty"`
	// Record gives the value that a field of a run's final record must have.
	Record *RecordExpectation `yaml:"record,omitempty" json:"record,omitempty"`
	// Trail lists the beginnings of lines that a run's trail must have in this order.
	Trail *TrailExpectation `yaml:"trail,omitempty" json:"trail,omitempty"`
	// Within is the longest time that a run may take from its start to its final state.
	Within *WithinExpectation `yaml:"within,omitempty" json:"within,omitempty"`
	// State is a CEL expression that must be true for a cluster's model state.
	State *StateExpectation `yaml:"state,omitempty" json:"state,omitempty"`

	// err is the error of a constructor. Expect reports it.
	err error
}

// CallExpectation selects calls of the hook Hook. The other fields narrow the selection: the node
// it runs on, the target, some of the arguments, the first words of the answer, and an event before
// or after the call. If a node repeats the recorded result of a write hook, that does not count as
// a call.
type CallExpectation struct {
	Hook   string         `yaml:"hook" json:"hook"`
	On     string         `yaml:"on,omitempty" json:"on,omitempty"`
	Target string         `yaml:"target,omitempty" json:"target,omitempty"`
	Args   map[string]any `yaml:"args,omitempty" json:"args,omitempty"`
	Result string         `yaml:"result,omitempty" json:"result,omitempty"`
	// Times is the exact number of calls. Zero means at least one.
	Times  int     `yaml:"times,omitempty" json:"times,omitempty"`
	Before Trigger `yaml:"before,omitempty" json:"before,omitzero"`
	After  Trigger `yaml:"after,omitempty" json:"after,omitzero"`
}

// WavesExpectation is the list of waves that Run must have planned for Stage. An empty Stage means
// the first one.
type WavesExpectation struct {
	Run   string     `yaml:"run" json:"run"`
	Stage string     `yaml:"stage,omitempty" json:"stage,omitempty"`
	Is    [][]string `yaml:"is" json:"is"`
}

// RunExpectation says how the run Name must end: its State and, if they are set, its Reason,
// whether it was Resumed, and what it left Open.
type RunExpectation struct {
	Name    string          `yaml:"name" json:"name"`
	State   engine.RunState `yaml:"state" json:"state"`
	Reason  string          `yaml:"reason,omitempty" json:"reason,omitempty"`
	Resumed *bool           `yaml:"resumed,omitempty" json:"resumed,omitempty"`
	Open    []string        `yaml:"open,omitempty" json:"open,omitempty"`
}

// RecordExpectation says that a field of Run's final record must be Is. Path is its JSON path, such
// as "plan[0].nodes.db-2.state" or "health.reason".
type RecordExpectation struct {
	Run  string `yaml:"run" json:"run"`
	Path string `yaml:"path" json:"path"`
	Is   any    `yaml:"is" json:"is"`
}

// TrailExpectation lists the lines that Run's trail must have in this order. Each entry of Has is
// the beginning of a line.
type TrailExpectation struct {
	Run string   `yaml:"run" json:"run"`
	Has []string `yaml:"has" json:"has"`
}

// WithinExpectation is the longest time that Run may take from its start to its final state.
type WithinExpectation struct {
	Run  string        `yaml:"run" json:"run"`
	Ends time.Duration `yaml:"ends" json:"ends"`
}

// StateExpectation is a CEL expression over the model state of Cluster. It can use cluster, nodes
// and now. A node has its state and its name, but not the other built-ins. The expression is
// checked at the end, or right after the event that At selects and the model's reactions to it.
type StateExpectation struct {
	Cluster string  `yaml:"cluster" json:"cluster"`
	Expr    string  `yaml:"expr" json:"expr"`
	At      Trigger `yaml:"at,omitempty" json:"at,omitzero"`
}

// State expects expr to be true for the cluster's model state at the end.
func State(cluster, expr string) Expectation {
	return Expectation{State: &StateExpectation{Cluster: cluster, Expr: expr}}
}

// StateAt expects expr to be true for the cluster's model state at the trigger, such as "reboot
// db-2".
func StateAt(trigger, cluster, expr string) Expectation {
	t, err := ParseTrigger(trigger)
	return cmpErr(Expectation{State: &StateExpectation{Cluster: cluster, Expr: expr, At: t}}, err)
}

// Called expects calls of hook. Narrow it with On, For, Args, Result, Times, Before and After.
func Called(hook string) Expectation { return Expectation{Called: &CallExpectation{Hook: hook}} }

// NotCalled expects no call of hook. Narrow it with On, For, Args, Result, Before and After.
func NotCalled(hook string) Expectation {
	return Expectation{NotCalled: &CallExpectation{Hook: hook}}
}

// call applies change to a copy of the expectation's CallExpectation.
func (e Expectation) call(change func(c *CallExpectation)) Expectation {
	switch {
	case e.Called != nil:
		c := *e.Called
		change(&c)
		e.Called = &c
	case e.NotCalled != nil:
		c := *e.NotCalled
		change(&c)
		e.NotCalled = &c
	default:
		e.err = fmt.Errorf("%s: only Called and NotCalled select calls", e)
	}
	return e
}

// On narrows Called or NotCalled to calls on node.
func (e Expectation) On(node string) Expectation {
	return e.call(func(c *CallExpectation) { c.On = node })
}

// For narrows Called or NotCalled to calls for target.
func (e Expectation) For(target string) Expectation {
	return e.call(func(c *CallExpectation) { c.Target = target })
}

// Args narrows Called or NotCalled to calls that have these arguments. Other arguments do not
// matter.
func (e Expectation) Args(args map[string]any) Expectation {
	return e.call(func(c *CallExpectation) { c.Args = args })
}

// Result narrows Called or NotCalled to calls whose answer begins with the words of result.
func (e Expectation) Result(result string) Expectation {
	return e.call(func(c *CallExpectation) { c.Result = result })
}

// Times expects exactly n calls.
func (e Expectation) Times(n int) Expectation {
	return e.call(func(c *CallExpectation) { c.Times = n })
}

// Before narrows Called or NotCalled to calls before the trigger, such as "reboot db-2".
func (e Expectation) Before(trigger string) Expectation {
	t, err := ParseTrigger(trigger)
	e = e.call(func(c *CallExpectation) { c.Before = t })
	return cmpErr(e, err)
}

// After narrows Called or NotCalled to calls after the trigger.
func (e Expectation) After(trigger string) Expectation {
	t, err := ParseTrigger(trigger)
	e = e.call(func(c *CallExpectation) { c.After = t })
	return cmpErr(e, err)
}

func cmpErr(e Expectation, err error) Expectation {
	if e.err == nil {
		e.err = err
	}
	return e
}

// Order expects events that match the selectors, in this order, such as "reboot db-1", "reboot
// db-3".
func Order(selectors ...string) Expectation {
	e := Expectation{}
	for _, s := range selectors {
		t, err := ParseTrigger(s)
		e = cmpErr(e, err)
		e.Order = append(e.Order, t)
	}
	if e.Order == nil {
		e.Order = []Trigger{}
	}
	return e
}

// Waves expects run to have planned these waves for its first stage. Use Stage for another stage.
func Waves(run string, waves [][]string) Expectation {
	return Expectation{Waves: &WavesExpectation{Run: run, Is: waves}}
}

// Stage selects the run's stage for Waves.
func (e Expectation) Stage(stage string) Expectation {
	if e.Waves == nil {
		return cmpErr(e, fmt.Errorf("%s: only Waves takes a stage", e))
	}
	w := *e.Waves
	w.Stage = stage
	e.Waves = &w
	return e
}

// Rebooted expects that exactly these nodes rebooted.
func Rebooted(nodes ...string) Expectation { return Expectation{Rebooted: nonNil(nodes)} }

// NotRebooted expects that none of these nodes rebooted.
func NotRebooted(nodes ...string) Expectation { return Expectation{NotRebooted: nonNil(nodes)} }

// Released expects that exactly these nodes were held and released.
func Released(nodes ...string) Expectation { return Expectation{Released: nonNil(nodes)} }

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// RunEnds expects run to end in state. Narrow it with Reason and Resumed.
func RunEnds(run string, state engine.RunState) Expectation {
	return Expectation{Run: &RunExpectation{Name: run, State: state}}
}

// Reason makes RunEnds also check the record's reason.
func (e Expectation) Reason(reason string) Expectation {
	if e.Run == nil {
		return cmpErr(e, fmt.Errorf("%s: only RunEnds takes a reason", e))
	}
	r := *e.Run
	r.Reason = reason
	e.Run = &r
	return e
}

// Resumed makes RunEnds also check whether the run was resumed.
func (e Expectation) Resumed(resumed bool) Expectation {
	if e.Run == nil {
		return cmpErr(e, fmt.Errorf("%s: only RunEnds takes resumed", e))
	}
	r := *e.Run
	r.Resumed = &resumed
	e.Run = &r
	return e
}

// Record expects the field at path of run's final record to be value.
func Record(run, path string, value any) Expectation {
	return Expectation{Record: &RecordExpectation{Run: run, Path: path, Is: value}}
}

// Trail expects lines that begin like this in run's trail, in this order.
func Trail(run string, lines ...string) Expectation {
	return Expectation{Trail: &TrailExpectation{Run: run, Has: nonNil(lines)}}
}

// Within expects run to end within d after its start.
func Within(run string, d time.Duration) Expectation {
	return Expectation{Within: &WithinExpectation{Run: run, Ends: d}}
}

// String describes the expectation in failure messages.
func (e Expectation) String() string {
	call := func(c *CallExpectation) string {
		s := c.Hook
		if c.On != "" {
			s += " on " + c.On
		}
		if c.Target != "" {
			s += " for " + c.Target
		}
		if len(c.Args) > 0 {
			data, _ := json.Marshal(c.Args)
			s += " with " + string(data)
		}
		if c.Result != "" {
			s += ": " + c.Result
		}
		if c.Times > 0 {
			s += fmt.Sprintf(" %d times", c.Times)
		}
		if !c.After.IsZero() {
			s += fmt.Sprintf(" after %q", c.After)
		}
		if !c.Before.IsZero() {
			s += fmt.Sprintf(" before %q", c.Before)
		}
		return s
	}
	switch {
	case e.Called != nil:
		return "called " + call(e.Called)
	case e.NotCalled != nil:
		return "not called " + call(e.NotCalled)
	case e.Order != nil:
		var sels []string
		for _, t := range e.Order {
			sels = append(sels, strconv.Quote(t.String()))
		}
		return "order " + strings.Join(sels, ", ")
	case e.Waves != nil:
		return fmt.Sprintf("waves of run %s %s: %v", e.Waves.Run, e.Waves.Stage, e.Waves.Is)
	case e.Rebooted != nil:
		return fmt.Sprintf("rebooted %v", e.Rebooted)
	case e.NotRebooted != nil:
		return fmt.Sprintf("not rebooted %v", e.NotRebooted)
	case e.Released != nil:
		return fmt.Sprintf("released %v", e.Released)
	case e.Run != nil:
		return fmt.Sprintf("run %s ends %s", e.Run.Name, e.Run.State)
	case e.Record != nil:
		return fmt.Sprintf("record of run %s: %s is %v", e.Record.Run, e.Record.Path, e.Record.Is)
	case e.Trail != nil:
		return fmt.Sprintf("trail of run %s has %q", e.Trail.Run, e.Trail.Has)
	case e.Within != nil:
		return fmt.Sprintf("run %s ends within %v", e.Within.Run, e.Within.Ends)
	case e.State != nil:
		at := "the end"
		if !e.State.At.IsZero() {
			at = strconv.Quote(e.State.At.String())
		}
		return fmt.Sprintf("state of cluster %s at %s: %s", e.State.Cluster, at, e.State.Expr)
	}
	return "an empty expectation"
}

// set returns the number of fields of the expectation that are set.
func (e Expectation) set() int {
	n := 0
	for _, ok := range []bool{e.Called != nil, e.NotCalled != nil, e.Order != nil, e.Waves != nil, e.Rebooted != nil,
		e.NotRebooted != nil, e.Released != nil, e.Run != nil, e.Record != nil, e.Trail != nil, e.Within != nil, e.State != nil} {
		if ok {
			n++
		}
	}
	return n
}

// expectation checks that x is complete and only uses names that the scenario has.
func (w *world) expectation(e *errs, path string, x Expectation) {
	if x.err != nil {
		e.add(path, "%v", x.err)
	}
	if x.set() != 1 {
		e.add(path, "takes one of called, notCalled, order, waves, rebooted, notRebooted, released, run, record, trail, within and state")
		return
	}
	run := func(name string) {
		if _, ok := w.runs[name]; !ok {
			e.add(path, "no run %s", name)
		}
	}
	nodes := func(names []string) {
		for _, n := range names {
			w.node(e, path, n)
		}
	}
	for _, c := range []*CallExpectation{x.Called, x.NotCalled} {
		if c == nil {
			continue
		}
		if !w.hooks[c.Hook] {
			e.add(path, "no hook %q in the bundles", c.Hook)
		}
		w.node(e, path, c.On)
		w.node(e, path, c.Target)
		w.trigger(e, path+".before", c.Before)
		w.trigger(e, path+".after", c.After)
		if c.Times < 0 || x.NotCalled != nil && c.Times != 0 {
			e.add(path, "times is a number from 1, of called alone")
		}
	}
	for i, t := range x.Order {
		w.trigger(e, fmt.Sprintf("%s.order[%d]", path, i), t)
		if t.Event == nil || t.Delay != 0 {
			e.add(fmt.Sprintf("%s.order[%d]", path, i), "an order takes events, without delays")
		}
	}
	nodes(x.Rebooted)
	nodes(x.NotRebooted)
	nodes(x.Released)
	switch {
	case x.Waves != nil:
		run(x.Waves.Run)
		for _, wave := range x.Waves.Is {
			nodes(wave)
		}
	case x.Run != nil:
		run(x.Run.Name)
	case x.Record != nil:
		run(x.Record.Run)
		if _, err := parsePath(x.Record.Path); err != nil {
			e.add(path+".record.path", "%v", err)
		}
	case x.Trail != nil:
		run(x.Trail.Run)
	case x.Within != nil:
		run(x.Within.Run)
	case x.State != nil:
		if _, ok := w.nodes[x.State.Cluster]; !ok {
			e.add(path+".state.cluster", "no cluster %q", x.State.Cluster)
		}
		w.trigger(e, path+".state.at", x.State.At)
		if w.model == nil {
			e.add(path+".state", "a state expectation needs a model")
		} else if _, iss := w.model.state.Compile(x.State.Expr); iss.Err() != nil {
			e.add(path+".state.expr", "%v", iss.Err())
		}
	}
}

// Expect checks each expectation against the result. It reports each one that fails as an error of
// t, and says what the simulation had instead.
func (r *Result) Expect(t testing.TB, expectations ...Expectation) {
	t.Helper()
	for i, x := range expectations {
		if err := r.check(x); err != nil {
			t.Errorf("expectation %d, %s: %v", i, x, err)
		}
	}
}

// merged returns the events of all clusters, sorted by time. Events of the same instant stay in the
// order of their cluster, and the clusters in the order of the scenario.
func (r *Result) merged() []simnode.Event {
	var all []simnode.Event
	for _, c := range r.clusters {
		all = append(all, r.history[c]...)
	}
	slices.SortStableFunc(all, func(a, b simnode.Event) int { return a.At.Compare(b.At) })
	return all
}

// index returns the position in events of the event that t selects. For a time, it is the first
// event at or after it. If there is none, it is len(events).
func index(events []simnode.Event, t Trigger) int {
	if t.Event == nil {
		for i, e := range events {
			if !e.At.Before(epoch.Add(t.At)) {
				return i
			}
		}
		return len(events)
	}
	seen := 0
	for i, e := range events {
		if t.Event.Matches(e) {
			if seen++; seen >= max(t.Event.Nth, 1) {
				return i
			}
		}
	}
	return len(events)
}

// epoch is the start of a simulation. Every synctest bubble's clock starts at this time.
var epoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// check returns nil if x is true, and otherwise an error that says what the simulation had.
func (r *Result) check(x Expectation) error {
	if x.err != nil {
		return x.err
	}
	events := r.merged()
	switch {
	case x.Called != nil || x.NotCalled != nil:
		c := cmp.Or(x.Called, x.NotCalled)
		from, to := 0, len(events)
		if !c.After.IsZero() {
			if from = index(events, c.After); from == len(events) {
				return fmt.Errorf("%q never happened", c.After)
			}
		}
		if !c.Before.IsZero() {
			if to = index(events, c.Before); to == len(events) {
				return fmt.Errorf("%q never happened", c.Before)
			}
		}
		var got, all []string
		for _, e := range events[from:to] {
			if e.Kind != simnode.KindHook || e.Replayed || e.Hook != c.Hook {
				continue
			}
			all = append(all, e.String())
			if c.On != "" && e.Node != c.On || c.Target != "" && e.Target != c.Target || !wordsPrefix(e.Result, c.Result) || !argsHave(e.Args, c.Args) {
				continue
			}
			got = append(got, e.String())
		}
		switch {
		case x.NotCalled != nil && len(got) > 0:
			return fmt.Errorf("it was called %d times: %q", len(got), got)
		case x.Called != nil && c.Times > 0 && len(got) != c.Times:
			return fmt.Errorf("it was called %d times: %q; calls of %s: %q", len(got), got, c.Hook, all)
		case x.Called != nil && len(got) == 0:
			if len(all) == 0 {
				return fmt.Errorf("%s was never called there", c.Hook)
			}
			return fmt.Errorf("no call matched; calls of %s: %q", c.Hook, all)
		}
	case x.Order != nil:
		at := 0
		for k, t := range x.Order {
			i := index(events[at:], t)
			if i == len(events[at:]) {
				if k > 0 && index(events, t) < len(events) {
					return fmt.Errorf("%q happened, but not after %q", t, x.Order[k-1])
				}
				return fmt.Errorf("%q never happened", t)
			}
			at += i + 1
		}
	case x.Waves != nil:
		rec := r.records[x.Waves.Run]
		if rec == nil {
			return fmt.Errorf("run %s has no record", x.Waves.Run)
		}
		for i, st := range rec.Plan {
			if x.Waves.Stage == "" && i == 0 || st.Stage == x.Waves.Stage {
				if !reflect.DeepEqual(st.Waves, x.Waves.Is) {
					return fmt.Errorf("stage %s planned %v", st.Stage, st.Waves)
				}
				return nil
			}
		}
		return fmt.Errorf("run %s has no stage %s", x.Waves.Run, x.Waves.Stage)
	case x.Rebooted != nil || x.NotRebooted != nil:
		rebooted := map[string]bool{}
		for _, e := range events {
			if e.Kind == simnode.KindReboot {
				rebooted[e.Node] = true
			}
		}
		got := slices.Sorted(maps.Keys(rebooted))
		if x.Rebooted != nil && !slices.Equal(got, slices.Sorted(slices.Values(x.Rebooted))) {
			return fmt.Errorf("%v rebooted", got)
		}
		for _, n := range x.NotRebooted {
			if rebooted[n] {
				return fmt.Errorf("%s rebooted", n)
			}
		}
	case x.Released != nil:
		released := map[string]bool{}
		for _, rec := range r.records {
			// A run whose plan was refused has no record, and held no node.
			if rec == nil {
				continue
			}
			for _, st := range rec.Plan {
				for name, n := range st.Nodes {
					if n.Holds > 0 && !n.Held {
						released[name] = true
					}
				}
			}
		}
		if got := slices.Sorted(maps.Keys(released)); !slices.Equal(got, slices.Sorted(slices.Values(x.Released))) {
			return fmt.Errorf("%v were released", got)
		}
	case x.Run != nil:
		rec := r.records[x.Run.Name]
		switch {
		case rec == nil:
			return fmt.Errorf("run %s has no record: it never started, or its plan was refused", x.Run.Name)
		case rec.State != x.Run.State:
			return fmt.Errorf("it ended %s (%s)", rec.State, rec.Reason)
		case x.Run.Reason != "" && rec.Reason != x.Run.Reason:
			return fmt.Errorf("its reason is %q", rec.Reason)
		case x.Run.Resumed != nil && *x.Run.Resumed != (len(rec.Resumes) > 0):
			return fmt.Errorf("it was resumed %d times", len(rec.Resumes))
		case x.Run.Open != nil && !slices.Equal(rec.Open, x.Run.Open):
			return fmt.Errorf("it left open %q", rec.Open)
		}
	case x.Record != nil:
		rec := r.records[x.Record.Run]
		if rec == nil {
			return fmt.Errorf("run %s has no record", x.Record.Run)
		}
		got, err := field(rec, x.Record.Path)
		if err != nil {
			return err
		}
		if !sameJSON(got, x.Record.Is) {
			return fmt.Errorf("it is %v", got)
		}
	case x.Trail != nil:
		lines := strings.Split(r.trails[x.Trail.Run], "\n")
		at := 0
		for _, want := range x.Trail.Has {
			i := slices.IndexFunc(lines[at:], func(l string) bool { return strings.HasPrefix(l, want) })
			if i < 0 {
				return fmt.Errorf("no line %q after line %d of the trail:\n%s", want, at, r.trails[x.Trail.Run])
			}
			at += i + 1
		}
	case x.Within != nil:
		start := index(events, Trigger{Event: &Selector{Kind: KindRun, Run: x.Within.Run, RunEvent: "started"}})
		if start == len(events) {
			return fmt.Errorf("run %s never started", x.Within.Run)
		}
		rec := r.records[x.Within.Run]
		if rec == nil {
			return fmt.Errorf("run %s has no record", x.Within.Run)
		}
		// The run ended at the last event with its final state.
		end := -1
		for i, e := range events {
			if e.Kind == KindRun && e.Run == x.Within.Run && e.Detail == runStates[rec.State] {
				end = i
			}
		}
		if end < 0 {
			return fmt.Errorf("run %s never ended", x.Within.Run)
		}
		if took := events[end].At.Sub(events[start].At); took > x.Within.Ends {
			return fmt.Errorf("it took %v", took)
		}
	case x.State != nil:
		return r.checkState(x.State)
	default:
		return fmt.Errorf("an empty expectation")
	}
	return nil
}

// checkState evaluates a state expectation. It uses the snapshot of the cluster's model state that
// applied after the event its trigger selects, or the last snapshot.
func (r *Result) checkState(x *StateExpectation) error {
	if r.model == nil {
		return fmt.Errorf("the scenario has no model")
	}
	snaps := r.states[x.Cluster]
	if len(snaps) == 0 {
		return fmt.Errorf("no cluster %s", x.Cluster)
	}
	snap, now := snaps[len(snaps)-1], time.Duration(0)
	if !x.At.IsZero() {
		events := r.history[x.Cluster]
		i := index(events, x.At)
		if i == len(events) {
			return fmt.Errorf("%q never happened", x.At)
		}
		now = events[i].At.Sub(epoch)
		for _, s := range snaps {
			if s.index <= i {
				snap = s
			}
		}
	} else {
		for _, e := range r.history[x.Cluster] {
			now = max(now, e.At.Sub(epoch))
		}
	}
	ast, iss := r.model.state.Compile(x.Expr)
	if iss.Err() != nil {
		return iss.Err()
	}
	p, err := r.model.state.Program(ast)
	if err != nil {
		return err
	}
	v, _, err := p.Eval(map[string]any{"cluster": snap.cluster, "nodes": snap.nodes, "now": now})
	if err != nil {
		return err
	}
	if b, ok := v.Value().(bool); !ok || !b {
		data, _ := json.Marshal(map[string]any{"cluster": snap.cluster, "nodes": snap.nodes})
		return fmt.Errorf("it is %v with the state %s", v, data)
	}
	return nil
}

// argsHave reports whether the call's arguments, as JSON, include those in want.
func argsHave(args string, want map[string]any) bool {
	if len(want) == 0 {
		return true
	}
	var got map[string]any
	if json.Unmarshal([]byte(args), &got) != nil {
		return false
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || !sameJSON(g, v) {
			return false
		}
	}
	return true
}

// sameJSON reports whether a and b have the same JSON encoding.
func sameJSON(a, b any) bool {
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var va, vb any
	return json.Unmarshal(ja, &va) == nil && json.Unmarshal(jb, &vb) == nil && reflect.DeepEqual(va, vb)
}

// pathStep is one step of a record path: a field's name or an index.
type pathStep struct {
	name  string
	index int
}

// parsePath parses a path such as "plan[0].nodes.db-2.state".
func parsePath(path string) ([]pathStep, error) {
	var steps []pathStep
	for part := range strings.SplitSeq(path, ".") {
		name, rest, _ := strings.Cut(part, "[")
		if name == "" && rest == "" {
			return nil, fmt.Errorf("path %q has an empty step", path)
		}
		if name != "" {
			steps = append(steps, pathStep{name: name, index: -1})
		}
		for rest != "" {
			i, after, ok := strings.Cut(rest, "]")
			n, err := strconv.Atoi(i)
			if !ok || err != nil || n < 0 {
				return nil, fmt.Errorf("path %q: %q is not an index", path, i)
			}
			steps = append(steps, pathStep{index: n})
			rest = strings.TrimPrefix(after, "[")
		}
	}
	return steps, nil
}

// field returns the value at path in the JSON form of rec.
func field(rec *engine.Record, path string) (any, error) {
	steps, err := parsePath(path)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	for i, s := range steps {
		switch x := v.(type) {
		case map[string]any:
			if s.index >= 0 {
				return nil, fmt.Errorf("%s is no list", stepsText(steps[:i]))
			}
			var ok bool
			if v, ok = x[s.name]; !ok {
				return nil, fmt.Errorf("the record has no %s", stepsText(steps[:i+1]))
			}
		case []any:
			if s.index < 0 || s.index >= len(x) {
				return nil, fmt.Errorf("the record has no %s", stepsText(steps[:i+1]))
			}
			v = x[s.index]
		default:
			return nil, fmt.Errorf("the record has no %s", stepsText(steps[:i+1]))
		}
	}
	return v, nil
}

func stepsText(steps []pathStep) string {
	var b strings.Builder
	for _, s := range steps {
		if s.index >= 0 {
			fmt.Fprintf(&b, "[%d]", s.index)
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s.name)
	}
	return b.String()
}
