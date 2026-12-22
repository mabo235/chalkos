package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simrand"
)

// runtime is the state of a running simulation: its clusters, the triggers that have not fired yet,
// the windows of the scripted answers, and the runs.
//
// Lock order: a cluster's lock first, then mu. The action of a trigger runs with the lock of the
// cluster it changes, and without mu. It must set the nodes' fields directly and record events with
// RecordLocked. Record and View.Crash would take the cluster's lock again.
type runtime struct {
	sc Scenario
	w  *world
	// t is the test of the simulation's bubble. The nodes of a rotation need it.
	t        *testing.T
	res      *Result
	ctx      context.Context
	clusters map[string]*simnode.Cluster
	// wake receives a signal when something happened: an event, the end of a run, or an action that
	// was due.
	wake chan struct{}
	// starts are the actions at the start, before any run. timed are the actions at a later time.
	starts []action
	timed  []timed
	// models has each cluster's model state, and is empty without a model. imageNames has the names
	// of the images by root hash. runKinds has the kinds of the runs by name.
	models     map[string]*modelState
	imageNames map[string]string
	runKinds   map[string]string

	mu      sync.Mutex
	watches []*watch
	// hooks and health are the windows of the scenario's Hooks and Health, by index.
	hooks, health []*window
	// counts is how often an Answer or Health has answered, by entry, node and hook. This picks its
	// next answer.
	counts map[countKey]int
	views  map[[2]string]*simnode.View
	// problems are the problems of the simulation so far, including those of the model. sometimes
	// has the model's sometimes invariants that were true at some point.
	problems  []string
	sometimes map[string]bool
	// pending is the number of actions that are due later. active is the number of current runs,
	// ended that of the finished ones.
	pending, active, ended int
	// crashed are the crashed executors by cluster. running has the watch of each current run, by
	// cluster and executor.
	crashed map[[2]string]bool
	running map[[2]string]*runWatch
	// stores has the stores of the executors, by cluster and executor. ctls has the controls of the
	// runs.
	stores map[[2]string]*engine.MemoryStore
	ctls   map[string]*runCtl
	// runLocks has the run lock of each cluster, for runs that use its shared store. fences has the
	// fence generation of the last side effect that each node accepted, by cluster and node.
	runLocks map[string]chan struct{}
	fences   map[[2]string]uint64
	// explore is the state of the exploration, or nil. runOf is the current run of each executor,
	// by cluster. total is the number of runs that the simulation waits for, and grows with each
	// resume after an injected crash. done is closed when the simulation ends.
	explore *exploring
	runOf   map[[2]string]Run
	total   int
	done    chan struct{}
	// interruptions are the interruptions that the disruptions started.
	interruptions *interruptions
}

// timed is an action at a virtual time since the start.
type timed struct {
	at  time.Duration
	act action
}

// action is what a trigger does. It runs with the lock of cluster, or without a lock if cluster is
// empty.
type action struct {
	cluster string
	do      func()
}

// watch is a trigger that waits for an event. The nth event that sel matches fires it, after delay.
type watch struct {
	path   string
	sel    Selector
	seen   int
	fired  bool
	delay  time.Duration
	action action
}

// window tells whether a scripted answer applies, from when it opens until it closes.
type window struct{ open, closed bool }

func (w *window) holds() bool { return w.open && !w.closed }

// countKey identifies the calls of a hook on a node that one Answer or Health answers.
type countKey struct {
	health     bool
	entry      int
	node, hook string
}

// newRuntime builds the scenario's clusters and registers its triggers.
func newRuntime(sc Scenario, w *world, res *Result, opts simOptions) (*runtime, error) {
	rt := &runtime{sc: sc, w: w, res: res, clusters: map[string]*simnode.Cluster{}, wake: make(chan struct{}, 1),
		counts: map[countKey]int{}, views: map[[2]string]*simnode.View{}, sometimes: map[string]bool{},
		crashed: map[[2]string]bool{}, running: map[[2]string]*runWatch{},
		stores: map[[2]string]*engine.MemoryStore{}, ctls: map[string]*runCtl{},
		runLocks: map[string]chan struct{}{}, fences: map[[2]string]uint64{},
		interruptions: &interruptions{ends: map[string]time.Time{}},
		runOf:         map[[2]string]Run{}, done: make(chan struct{}),
		models: map[string]*modelState{}, imageNames: map[string]string{string(unnamed): ""}, runKinds: map[string]string{}}
	for _, img := range sc.Images {
		rt.imageNames[string(img.root())] = img.Name
	}
	for _, r := range sc.Runs {
		rt.runKinds[r.Name] = string(r.Kind)
	}
	for _, c := range sc.Clusters {
		cl, err := sc.cluster(w, c)
		if err != nil {
			return nil, fmt.Errorf("cluster %s: %w", c.Name, err)
		}
		cl.OnEvent = rt.onEvent(c.Name)
		cl.Answer = rt.answer
		cl.Seed = opts.seed
		cl.Boot, cl.Latency = span(sc.Boot), span(sc.Latency)
		if opts.explore != nil {
			// In an exploration, latencies and boot times are random, so that the seed decides the
			// order in which concurrent calls finish.
			if len(sc.Latency) == 0 {
				cl.Latency = simrand.Range{Min: time.Millisecond, Max: 40 * time.Millisecond}
			}
			if len(sc.Boot) == 0 {
				cl.Boot = simrand.Range{Min: 30 * time.Second, Max: 90 * time.Second}
			}
		}
		if w.model != nil {
			rt.models[c.Name] = newModelState(w.model.m, c)
		}
		if rec := w.records[c.Name]; rec != nil {
			// Put the record into the store of its executor, so that a run can resume it by the
			// cluster's name.
			store := &engine.MemoryStore{}
			if _, err := store.Save(context.Background(), rec, ""); err != nil {
				return nil, fmt.Errorf("cluster %s: %w", c.Name, err)
			}
			rt.stores[[2]string{c.Name, rec.Executor}] = store
		}
		rt.clusters[c.Name] = cl
	}
	if opts.explore != nil {
		rt.explore = &exploring{seed: opts.seed, rates: opts.explore.Faults, counts: map[string]int{}}
		if opts.explore.Only != nil {
			rt.explore.only = map[string]bool{}
			for _, k := range opts.explore.Only {
				rt.explore.only[k] = true
			}
		}
	}
	rt.total = len(sc.Runs)
	for i, r := range sc.runs() {
		ctl := &runCtl{stopper: engine.NewStopper(), lease: &lease{}, interruptions: rt.interruptions}
		rt.ctls[r.Name] = ctl
		rt.at(fmt.Sprintf("runs[%d].at", i), r.At, action{do: func() { rt.start(r) }})
		if !r.Stop.IsZero() {
			rt.at(fmt.Sprintf("runs[%d].stop", i), r.Stop, action{do: func() { ctl.stopper.Stop() }})
		}
		if !r.Crash.IsZero() {
			rt.at(fmt.Sprintf("runs[%d].crash", i), r.Crash, action{cluster: r.Cluster, do: func() { rt.crash(r) }})
		}
		if !r.LeaseLapses.IsZero() {
			rt.at(fmt.Sprintf("runs[%d].leaseLapses", i), r.LeaseLapses, action{do: func() { ctl.lease.lapsed.Store(true) }})
		}
	}
	for i, a := range sc.Hooks {
		rt.hooks = append(rt.hooks, rt.window(fmt.Sprintf("hooks[%d]", i), a.Window))
	}
	for i, h := range sc.Health {
		rt.health = append(rt.health, rt.window(fmt.Sprintf("health[%d]", i), h.Window))
	}
	for i, f := range sc.Faults {
		cluster := w.clusterOf[f.Node]
		cl := rt.clusters[cluster]
		rt.at(fmt.Sprintf("faults[%d].at", i), f.At, action{cluster: cluster, do: func() {
			// A model sees the node as faulted while the fault lasts. Set this before the events of
			// the fault are recorded.
			faulted := func(on bool) {
				if ms := rt.models[cluster]; ms != nil && f.Do == Down {
					ms.faulted[f.Node] = on
				}
			}
			faulted(true)
			revert := fault(cl, f)
			if revert != nil && f.Lasting > 0 {
				rt.after(f.Lasting, action{cluster: cluster, do: func() {
					faulted(false)
					revert()
				}})
			}
		}})
	}
	return rt, nil
}

// at registers act for the trigger t: at the start, at a time, or after an event.
func (rt *runtime) at(path string, t Trigger, act action) {
	switch {
	case t.Event != nil:
		rt.watches = append(rt.watches, &watch{path: path, sel: *t.Event, delay: t.Delay, action: act})
	case t.At == 0:
		rt.starts = append(rt.starts, act)
	default:
		// simulate starts the timers, once every trigger is registered.
		rt.timed = append(rt.timed, timed{t.At, act})
	}
}

// after runs act once d has passed.
func (rt *runtime) after(d time.Duration, act action) {
	rt.mu.Lock()
	rt.pending++
	rt.mu.Unlock()
	go func() {
		time.Sleep(d)
		rt.do(act)
		rt.mu.Lock()
		rt.pending--
		rt.mu.Unlock()
		rt.signal()
	}()
}

// do runs act with the lock of its cluster.
func (rt *runtime) do(act action) {
	if act.cluster != "" {
		defer rt.clusters[act.cluster].Lock()()
	}
	act.do()
}

// signal wakes simulate, which then checks whether the simulation has ended.
func (rt *runtime) signal() {
	select {
	case rt.wake <- struct{}{}:
	default:
	}
}

// window returns the window of an answer. Its triggers open and close it.
func (rt *runtime) window(path string, win Window) *window {
	w := &window{}
	end := action{do: func() {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		w.closed = true
	}}
	rt.at(path+".from", win.From, action{do: func() {
		rt.mu.Lock()
		w.open = true
		rt.mu.Unlock()
		if win.Lasting > 0 {
			rt.after(win.Lasting, end)
		}
	}})
	if !win.Until.IsZero() {
		rt.at(path+".until", win.Until, end)
	}
	return w
}

// onEvent returns the OnEvent function of cluster. It checks the built-in invariants, injects
// faults, lets the model react, and fires the triggers that wait for the event. It runs with the
// cluster's lock.
func (rt *runtime) onEvent(cluster string) func(simnode.Event) {
	return func(e simnode.Event) {
		rt.signal()
		rt.dead(cluster, e)
		rt.fenced(cluster, e)
		rt.inject(cluster, e)
		if e.Executor != "" && e.Kind != simnode.KindRequest && e.Kind != simnode.KindHook && e.Kind != KindRun {
			rt.mu.Lock()
			w := rt.running[[2]string{cluster, e.Executor}]
			rt.mu.Unlock()
			if w != nil {
				w.touch()
			}
		}
		if rt.models[cluster] != nil {
			rt.react(cluster, e)
		}
		var fire []*watch
		rt.mu.Lock()
		for _, w := range rt.watches {
			if w.fired || !w.sel.Matches(e) {
				continue
			}
			w.seen++
			if w.seen >= max(w.sel.Nth, 1) {
				w.fired = true
				fire = append(fire, w)
			}
		}
		rt.mu.Unlock()
		for _, w := range fire {
			if w.delay == 0 && (w.action.cluster == "" || w.action.cluster == cluster) {
				w.action.do()
				continue
			}
			// Never take another cluster's lock while holding this one. Run such an action in a
			// goroutine of its own, at the same instant.
			rt.after(w.delay, w.action)
		}
	}
}

// answer is the Answer function of the clusters. The scenario's scripted answers come first, then
// the answers that an exploration injects, then the model's. It runs with the lock of the call's
// cluster.
func (rt *runtime) answer(call simnode.Call) (string, bool) {
	if a, ok := rt.scripted(call); ok {
		return a, true
	}
	if a, ok := rt.injected(call); ok {
		return a, true
	}
	if rt.w.model != nil {
		return rt.modelAnswer(rt.w.clusterOf[call.Node], call)
	}
	return "", false
}

// scripted returns the answer of the scenario to call, if there is one. It uses the latest entry of
// Hooks that matches the call and whose window is open. For a cluster health hook, it otherwise
// uses the latest entry of Health with an open window. An entry counts its calls per node and hook,
// and its last answer repeats.
func (rt *runtime) scripted(call simnode.Call) (string, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	pick := func(k countKey, answers []string) string {
		a := answers[min(rt.counts[k], len(answers)-1)]
		rt.counts[k]++
		return a
	}
	for i := len(rt.sc.Hooks) - 1; i >= 0; i-- {
		a := rt.sc.Hooks[i]
		if a.Hook == call.Hook && (a.On == "" || a.On == call.Node) && (a.Target == "" || a.Target == call.Target) && rt.hooks[i].holds() {
			return pick(countKey{entry: i, node: call.Node, hook: call.Hook}, a.Answers), true
		}
	}
	if !rt.w.health[call.Hook] {
		return "", false
	}
	for i := len(rt.sc.Health) - 1; i >= 0; i-- {
		h := rt.sc.Health[i]
		if !rt.health[i].holds() {
			continue
		}
		answers := h.Answers
		if h.Answer != "" {
			answers = []string{h.Answer}
		}
		return pick(countKey{health: true, entry: i, node: call.Node, hook: call.Hook}, answers), true
	}
	return "", false
}

// fault applies f to its node in cl, and returns the function that ends it. The result is nil for
// faults that do not end: those that affect a number of calls, and a slow pull. The caller must
// hold cl's lock.
func fault(cl *simnode.Cluster, f Fault) (revert func()) {
	n := cl.Nodes[f.Node]
	flag := func(p *bool) func() {
		*p = true
		return func() { *p = false }
	}
	switch f.Do {
	case Down:
		if f.From != "" {
			if n.DownFrom == nil {
				n.DownFrom = map[string]bool{}
			}
			n.DownFrom[f.From] = true
		} else {
			n.Down = true
		}
		cl.RecordLocked(simnode.Event{Kind: KindDown, Node: n.Name, Executor: f.From})
		return func() {
			if f.From != "" {
				delete(n.DownFrom, f.From)
			} else {
				n.Down = false
			}
			cl.RecordLocked(simnode.Event{Kind: KindUp, Node: n.Name, Executor: f.From})
		}
	case BootFails:
		return flag(&n.Unhealthy)
	case FallsBack:
		return flag(&n.FallsBack)
	case BootHangs:
		return flag(&n.BootHangs)
	case DeactivateFails:
		return flag(&n.DeactivateFails)
	case LoseAnswers:
		n.LoseAnswers += f.Count
	case Unreached:
		n.Unreached += f.Count
	case SlowPull:
		n.Pull = f.Lasting
	}
	return nil
}

// start starts r on its cluster. The run uses its executor's view, and a store that also records
// the run's changes as events. The store belongs to the executor, so a later run can resume from
// it. After a crash, the executor's next run gets a new view, like a new process.
func (rt *runtime) start(r Run) {
	cl := rt.clusters[r.Cluster]
	ctl := rt.ctls[r.Name]
	rt.mu.Lock()
	rt.active++
	key := [2]string{r.Cluster, r.executor()}
	view, ok := rt.views[key]
	if !ok {
		view = cl.View(r.executor())
		rt.views[key] = view
	}
	// A shared store belongs to the cluster, like the run directory of one machine. Its runs take
	// the cluster's run lock one after the other.
	skey := key
	if r.Store == StoreShared {
		skey = [2]string{r.Cluster, ""}
	}
	store, ok := rt.stores[skey]
	if !ok {
		store = &engine.MemoryStore{}
		rt.stores[skey] = store
	}
	lock := rt.runLocks[r.Cluster]
	if lock == nil {
		lock = make(chan struct{}, 1)
		rt.runLocks[r.Cluster] = lock
	}
	w := &runWatch{last: time.Now(), kinds: map[string]bool{}}
	rt.running[key] = w
	rt.runOf[key] = r
	// After a crash, the executor's next run is a new process. Its requests must not count as those
	// of a dead executor.
	delete(rt.crashed, key)
	ctx, cancel := context.WithCancel(rt.ctx)
	ctl.view, ctl.cancel, ctl.out = view, cancel, &lines{said: w.said}
	ctl.rec = &recorder{store: store, c: cl, rt: rt, watch: w, run: r.Name, executor: r.executor()}
	rt.mu.Unlock()
	ctx = engine.WithStopper(ctx, ctl.stopper)
	done := make(chan struct{})
	go func() {
		defer cancel()
		if r.Kind == KindRotate || r.Kind == KindBringUp {
			for _, c := range rt.sc.Clusters {
				if c.Name == r.Cluster {
					var trail string
					var err error
					if r.Kind == KindRotate {
						trail, err = rt.sc.rotate(rt.t, rt.w, c, r)
					} else {
						trail, err = rt.sc.bringUp(rt.t, rt.w, c)
					}
					if err != nil {
						trail += string(r.Kind) + " refused: " + err.Error() + "\n"
					}
					ctl.out.lines = strings.Split(strings.TrimSuffix(trail, "\n"), "\n")
				}
			}
			close(done)
			rt.mu.Lock()
			rt.res.trails[r.Name] = ctl.out.trail(nil)
			ctl.ended = true
			delete(rt.running, key)
			delete(rt.runOf, key)
			rt.active--
			rt.ended++
			rt.mu.Unlock()
			rt.signal()
			return
		}
		if r.Store == StoreShared {
			// Wait for the run lock, as OpenFileStoreWait does. A crash ends the wait.
			select {
			case lock <- struct{}{}:
				defer func() { <-lock }()
			case <-ctx.Done():
			}
		}
		go rt.watchRun(r, w, time.Now(), cancel, done)
		// Record this in the run's goroutine. start itself may run in OnEvent, which holds the
		// cluster's lock.
		if r.Resume != "" {
			cl.Record(simnode.Event{Kind: KindResume, Run: r.Resume, Executor: r.executor()})
		}
		trail, rec := run(ctx, cl, view, ctl, r)
		close(done)
		if ctl.rec.killed() {
			// The record of a crashed run is whatever its store saved.
			rec, _, _ = store.Load(context.Background())
		}
		rt.mu.Lock()
		rt.res.trails[r.Name], rt.res.records[r.Name] = trail, rec
		ctl.ended = true
		delete(rt.running, key)
		delete(rt.runOf, key)
		rt.active--
		rt.ended++
		rt.mu.Unlock()
		rt.signal()
	}()
}

// CrashDrain is how long the goroutines of a crashed run may take to return after its context
// ended.
const CrashDrain = 5 * time.Minute

// runCtl has what a trigger needs to stop or crash a run, or to let its lease lapse. start sets
// these fields under mu.
type runCtl struct {
	stopper *engine.Stopper
	lease   *lease
	view    *simnode.View
	cancel  context.CancelFunc
	out     *lines
	rec     *recorder
	ended   bool
	// interruptions are those of the scenario. All runs share them.
	interruptions *interruptions
}

// saved returns the last record that this run saved. The caller must hold the runtime's lock.
func (ctl *runCtl) saved() *engine.Record {
	if ctl == nil || ctl.rec == nil {
		return nil
	}
	ctl.rec.mu.Lock()
	defer ctl.rec.mu.Unlock()
	return ctl.rec.last
}

// lease is the lease of a run. A trigger can let it lapse.
type lease struct{ lapsed atomic.Bool }

func (l *lease) Check(time.Time) error {
	if l.lapsed.Load() {
		return errors.New("the executor's lease lapsed")
	}
	return nil
}

// crash kills run r's executor. Its view refuses every call, its store saves nothing more, its
// trail ends and its context is cancelled. Its goroutines must return within CrashDrain. The caller
// must hold the lock of r's cluster.
func (rt *runtime) crash(r Run) {
	rt.mu.Lock()
	ctl := rt.ctls[r.Name]
	started := ctl.cancel != nil && !ctl.ended
	if started {
		// The executor's next run is a new process and gets a new view.
		delete(rt.views, [2]string{r.Cluster, r.executor()})
	}
	rt.mu.Unlock()
	if !started {
		rt.problem("run %s: its crash came while it did not run", r.Name)
		return
	}
	ctl.view.CrashLocked()
	ctl.rec.kill()
	ctl.out.kill()
	ctl.cancel()
	rt.after(CrashDrain, action{do: func() {
		rt.mu.Lock()
		ended := ctl.ended
		rt.mu.Unlock()
		if !ended {
			rt.problem("run %s: the engine did not return within %v of its executor's crash: it ignores cancellation", r.Name, CrashDrain)
		}
	}})
}

// simulate runs the simulation until every run ended, or until none can start any more because no
// run, action or boot is left. It returns the problems of the simulation, including the triggers
// that never fired.
func (rt *runtime) simulate(ctx context.Context) []string {
	rt.ctx = ctx
	for _, t := range rt.timed {
		rt.after(t.at, t.act)
	}
	ticking := rt.tick()
	defer func() {
		close(rt.done)
		ticking.Wait()
	}()
	for _, act := range rt.starts {
		rt.do(act)
	}
	for {
		// Now every other goroutine waits, either for a timer or forever.
		synctest.Wait()
		rt.mu.Lock()
		done := rt.ended == rt.total
		idle := rt.active == 0 && rt.pending == 0
		pending := rt.pending
		rt.mu.Unlock()
		// Also wait for the actions that are still due, such as the end of a fault. A bubble cannot
		// end while goroutines are waiting.
		if (done || idle && !rt.booting()) && pending == 0 {
			break
		}
		<-rt.wake
	}
	rt.orphans()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	problems := slices.Clone(rt.problems)
	for _, w := range rt.watches {
		if !w.fired {
			problems = append(problems, fmt.Sprintf("%s: the trigger %q never fired", w.path, w.sel))
		}
	}
	return problems
}

// booting reports whether a node of any cluster is about to boot.
func (rt *runtime) booting() bool {
	for _, c := range rt.clusters {
		if c.Booting() {
			return true
		}
	}
	return false
}

// recorder is the in-memory store of a run. It also records the run's changes as events in its
// cluster's history:
//   - "started", "paused", "resumed" and the final state
//   - "stage S" once a stage runs
//   - "wave K" once a node of a stage's Kth wave is no longer Pending
//   - "saved N STATE STEP" once a save changes the state or step of node N
type recorder struct {
	store         *engine.MemoryStore
	c             *simnode.Cluster
	rt            *runtime
	watch         *runWatch
	run, executor string

	mu sync.Mutex
	// dead is set once the run's executor crashed. After that, nothing more is saved.
	dead bool
	// last is the last saved record.
	last   *engine.Record
	state  engine.RunState
	stages map[string]bool
	waves  map[string]map[int]bool
}

// Save saves rec and records what changed since the last saved record.
func (r *recorder) Save(ctx context.Context, rec *engine.Record, version string) (string, error) {
	if r.killed() {
		return version, nil
	}
	v, err := r.store.Save(ctx, rec, version)
	if err != nil || rec.ID == "" {
		return v, err
	}
	r.mu.Lock()
	changes := r.changes(rec)
	changed := !same(r.last, rec)
	r.last = cloneRecord(rec)
	r.mu.Unlock()
	r.watch.mu.Lock()
	r.watch.state = rec.State
	if changed {
		r.watch.last = time.Now()
	}
	r.watch.mu.Unlock()
	r.rt.taken(r.run, rec)
	for _, detail := range changes {
		r.c.Record(simnode.Event{Kind: KindRun, Run: r.run, Executor: r.executor, Detail: detail})
	}
	return v, nil
}

// Load returns the executor's record.
func (r *recorder) Load(ctx context.Context) (*engine.Record, string, error) {
	return r.store.Load(ctx)
}

// Trail adds to the run's trail, unless its executor crashed.
func (r *recorder) Trail(ctx context.Context, e engine.TrailEntry) error {
	if r.killed() {
		return nil
	}
	return r.store.Trail(ctx, e)
}

func (r *recorder) kill() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dead = true
}

func (r *recorder) killed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dead
}

// runStates has the event for each state that a run can reach.
var runStates = map[engine.RunState]string{
	engine.Paused: "paused", engine.Stopped: "stopped", engine.Failed: "failed",
	engine.FencedOut: "fenced", engine.Succeeded: "succeeded", engine.RolledBack: "rolled-back",
}

// changes returns the events for what changed in rec since the last saved record. The caller must
// hold r.mu.
func (r *recorder) changes(rec *engine.Record) []string {
	var out []string
	if r.stages == nil {
		r.stages, r.waves = map[string]bool{}, map[string]map[int]bool{}
		out = append(out, "started")
	}
	if rec.State != r.state {
		switch {
		case rec.State == engine.Running && r.state == engine.Paused:
			out = append(out, "resumed")
		case runStates[rec.State] != "":
			out = append(out, runStates[rec.State])
		}
		r.state = rec.State
	}
	for i, st := range rec.Plan {
		// If a node's part of the record changed, the run saved a step: either the side effect it
		// is about to send, or the node's answer.
		if r.last != nil {
			for _, name := range slices.Sorted(maps.Keys(st.Nodes)) {
				n := st.Nodes[name]
				if i < len(r.last.Plan) && sameStep(r.last.Plan[i].Nodes[name], n) {
					continue
				}
				out = append(out, strings.TrimSpace(fmt.Sprintf("saved %s %s %s", name, n.State, n.Step)))
			}
		}
		if st.State == engine.Running && !r.stages[st.Stage] {
			r.stages[st.Stage] = true
			out = append(out, "stage "+st.Stage)
		}
		if r.waves[st.Stage] == nil {
			r.waves[st.Stage] = map[int]bool{}
		}
		for k, wave := range st.Waves {
			if r.waves[st.Stage][k+1] {
				continue
			}
			for _, name := range wave {
				if n := st.Nodes[name]; n != nil && n.State != engine.Pending && n.State != "" {
					r.waves[st.Stage][k+1] = true
					out = append(out, fmt.Sprintf("wave %d", k+1))
					break
				}
			}
		}
	}
	return out
}

// sameStep reports whether two records of a node are at the same point: the same state and step,
// held or not, with the same dispatch and expectation.
func sameStep(a, b *engine.NodeRecord) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.State == b.State && a.Step == b.Step && a.Held == b.Held && a.Dispatched.Equal(b.Dispatched) && sameJSON(a.Expect, b.Expect)
}

// cloneRecord returns a deep copy of rec, made through JSON.
func cloneRecord(rec *engine.Record) *engine.Record {
	data, err := json.Marshal(rec)
	if err != nil {
		return nil
	}
	var c engine.Record
	if json.Unmarshal(data, &c) != nil {
		return nil
	}
	return &c
}
