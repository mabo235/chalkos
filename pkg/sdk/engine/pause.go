package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// DefaultMaxPause is used when Request.MaxPause is zero.
const DefaultMaxPause = 30 * time.Minute

// These are the reasons of a Paused run.
const (
	// PausedDegraded means that the cluster's health is degraded unexpectedly.
	PausedDegraded = "ClusterDegraded"
	// PausedGateTimeout means that a gate timed out in a phase that pauses on a timeout.
	PausedGateTimeout = "GateTimeout"
)

// errMaxPause ends a pause that reached the run's MaxPause. errStopRequested ends a pause or a
// settle when the run's Stopper asks for a stop.
var (
	errMaxPause      = errors.New("the pause lasted --max-pause")
	errStopRequested = errors.New("a stop was requested")
)

// ErrDegraded means that a run refused to start because the cluster's health is not OK.
var ErrDegraded = errors.New("the cluster is degraded")

// degradedError is ErrDegraded with the cluster and its reported health.
type degradedError struct {
	cluster string
	obs     HealthObservation
}

func (e degradedError) Error() string {
	return fmt.Sprintf("%s: cluster health %s; the run starts on a healthy cluster, or with --allow-degraded=<why> to start anyway", e.cluster, e.obs)
}

func (degradedError) Is(target error) bool { return target == ErrDegraded }

// stoppable returns a context that ends with ctx, or with errStopRequested once a stop of the run
// is requested.
func (e *Engine) stoppable(ctx context.Context) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancelCause(ctx)
	if stop := e.stopRequested; stop != nil {
		go func() {
			select {
			case <-stop:
				cancel(errStopRequested)
			case <-c.Done():
			}
		}()
	}
	return c, func() { cancel(nil) }
}

// stopAt stops the run at the safe point where because of a stop request. Every node of the run
// then stops at its next safe point. The caller holds pauseMu.
func (e *Engine) stopAt(where string) error {
	if e.pausedOut == nil {
		e.mu.Lock()
		e.pausedOut = &StoppedError{ID: e.rec.ID, At: where}
		e.mu.Unlock()
	}
	return e.pausedOut
}

// PausedError is returned by Run when a pause reached MaxPause. The run ID stopped at the safe
// point At, for example "before cp2's hold", because of Health. Its record says Paused, and
// --resume continues it.
type PausedError struct {
	ID, At string
	Health HealthObservation
}

func (e *PausedError) Error() string {
	return fmt.Sprintf("paused %s %s: %s", e.ID, e.At, e.Health)
}

func (e *Engine) maxPause() time.Duration { return cmp.Or(e.req.MaxPause, DefaultMaxPause) }

// preflightHealth looks once at the cluster health of each flavor of the run whose descriptor
// defines one. The run watches these from then on. If health is not OK, the run refuses to start,
// unless AllowDegraded gives a reason, which the record keeps. A resume always starts, but pauses
// at its first safe point until health has settled.
func (e *Engine) preflightHealth(ctx context.Context) error {
	e.healths, e.degradedStart = nil, ""
	ds := e.descriptors()
	for _, fl := range slices.Sorted(maps.Keys(ds)) {
		h := newHealth(e, ds[fl])
		if h == nil {
			continue
		}
		e.healths = append(e.healths, h)
		at := time.Now()
		ok, obs, facts := h.look(ctx)
		if !ok && e.req.Resume == nil && e.req.AllowDegraded == "" {
			return degradedError{e.Nodes.Cluster().Name(), obs}
		}
		h.note(at, ok, obs, facts)
		if !ok && e.req.Resume == nil {
			e.degradedStart = e.req.AllowDegraded
		}
	}
	return nil
}

// healthOf returns the cluster health of the flavor, or nil if it has none.
func (e *Engine) healthOf(fl string) *health {
	for _, h := range e.healths {
		if h.p.flavor == fl {
			return h
		}
	}
	return nil
}

// watchHealth looks at the cluster health of the run's flavors at every interval. The returned
// function ends this and waits until no look is running.
func (e *Engine) watchHealth(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{}, len(e.healths))
	for _, h := range e.healths {
		go func() {
			defer func() { done <- struct{}{} }()
			h.run(ctx)
		}()
	}
	return func() {
		cancel()
		for range e.healths {
			<-done
		}
	}
}

// expectFrom opens the window for the degradation that the node's phase may cause, if its
// descriptor declares one with expectDegraded. The window closes with the settle after the node.
func (e *Engine) expectFrom(n *node, ph Phase) {
	p, ok := n.policy.(*descriptorPolicy)
	if !ok {
		return
	}
	ed := p.d.Phases[string(ph)].ExpectDegraded
	if h := e.healthOf(p.flavor); h != nil && ed != nil {
		h.open(n.name, string(ph), ed)
	}
}

// settle waits until each cluster health has been OK for its settle time. The run does this before
// its first wave and after each wave. The time counts from this safe point, or from when that
// health turned OK. A degradation that no window covers pauses the run here. If one health degrades
// while another settles, both must settle again.
func (e *Engine) settle(ctx context.Context, where string) error {
	start := time.Now()
	wait, cancel := e.stoppable(ctx)
	defer cancel()
	for {
		for _, h := range e.healths {
			if err := e.settleOne(ctx, wait, h, start, where); err != nil {
				return err
			}
		}
		if !e.anyDegraded() {
			return nil
		}
	}
}

// settleOne waits for h to settle since start, and pauses the run at where if h is degraded. wait
// is ctx, but a stop request also ends it.
func (e *Engine) settleOne(ctx, wait context.Context, h *health, start time.Time, where string) error {
	for {
		degraded, err := h.await(wait, start, true)
		// A stop request takes precedence, even if the cluster settled at the same moment.
		if err == nil && e.stopAsked() {
			err = errStopRequested
		}
		if errors.Is(err, errStopRequested) {
			e.pauseMu.Lock()
			defer e.pauseMu.Unlock()
			return e.stopAt(where)
		}
		if err != nil {
			return err
		}
		if !degraded {
			e.say("cluster: settle %s: OK", shortDuration(h.settle))
			return nil
		}
		// If the cluster is healthy again by now, pause returns immediately and the settle
		// continues.
		obs, _ := h.degraded()
		if err := e.pause(ctx, PausedDegraded, obs, where, e.maxPause()); err != nil {
			return err
		}
	}
}

// stopAsked reports whether the run's Stopper has asked for a stop.
func (e *Engine) stopAsked() bool {
	select {
	case <-e.stopRequested:
		return e.stopRequested != nil
	default:
		return false
	}
}

// safePoint pauses the run at a safe point, such as before a node's hold, while a cluster health is
// degraded unexpectedly.
func (e *Engine) safePoint(ctx context.Context, where string) error {
	for _, h := range e.healths {
		if obs, ok := h.degraded(); ok {
			return e.pause(ctx, PausedDegraded, obs, where, e.maxPause())
		}
	}
	e.pauseMu.Lock()
	defer e.pauseMu.Unlock()
	return e.pausedOut
}

// pause pauses the run at the safe point where, because of why and obs. The record says Paused
// until each cluster health has been OK for its settle time, and then the run continues.
//
// If the pause takes longer than limit, the run stops with a *PausedError. A stop request ends the
// pause with a *StoppedError. Every other node of the run gets the same error at its next safe
// point. Only one node pauses at a time. If the run has resumed when the next node gets its turn,
// that node continues.
//
// If a gate timed out and there is no cluster health to wait for, the phase runs again at once,
// until limit.
func (e *Engine) pause(ctx context.Context, why string, obs HealthObservation, where string, limit time.Duration) error {
	e.pauseMu.Lock()
	defer e.pauseMu.Unlock()
	if e.pausedOut != nil {
		return e.pausedOut
	}
	if why == PausedDegraded && !e.anyDegraded() {
		return nil
	}
	if limit > 0 && len(e.healths) == 0 {
		e.say("run: %s %s: %s; running the phase again", why, where, obs)
		return nil
	}
	if err := e.paused(ctx, Paused, why, &obs); err != nil {
		return err
	}
	if limit <= 0 {
		return e.pauseEnds(where, obs)
	}
	resumes := "resumes once the cluster is healthy"
	if settle := e.longestSettle(); settle > 0 {
		resumes = fmt.Sprintf("resumes %s after the cluster is healthy", shortDuration(settle))
	}
	e.say("run: paused: %s at a safe point (%s); %s", why, where, resumes)
	stoppable, stop := e.stoppable(ctx)
	defer stop()
	wait, cancel := context.WithTimeoutCause(stoppable, limit, errMaxPause)
	defer cancel()
	start := time.Now()
	// All healths must be settled at the same time. If one degraded while another settled, wait for
	// it again. If the wait ended because of its limit or a stop, the run does not resume.
	for settled := false; !settled; {
		for _, h := range e.healths {
			err := h.awaitSettled(wait, start)
			if err == nil {
				err = context.Cause(wait)
			}
			switch {
			case errors.Is(err, errStopRequested):
				return e.stopAt(where)
			case errors.Is(err, errMaxPause):
				// A pause for degraded health ends with the last observed health. A pause for a
				// gate's timeout keeps the gate's answer, even if health has degraded since.
				if last, ok := h.degraded(); ok && why == PausedDegraded {
					obs = last
				}
				return e.pauseEnds(where, obs)
			case err != nil:
				return err
			}
		}
		settled = !e.anyDegraded()
	}
	for _, h := range e.healths {
		e.say("cluster: settle %s: OK", shortDuration(h.settle))
	}
	if err := e.paused(ctx, Running, "", nil); err != nil {
		return err
	}
	e.say("run: resumed")
	return nil
}

// pauseEnds stops the paused run at where and records obs as the cause. Every node then stops at
// its next safe point. The caller holds pauseMu.
func (e *Engine) pauseEnds(where string, obs HealthObservation) error {
	e.mu.Lock()
	e.rec.Health = &obs
	e.pausedOut = &PausedError{ID: e.rec.ID, At: where, Health: obs}
	e.mu.Unlock()
	return e.pausedOut
}

// paused records the run's state with why and obs, and saves the record.
func (e *Engine) paused(ctx context.Context, state RunState, why string, obs *HealthObservation) error {
	e.mu.Lock()
	e.rec.State, e.rec.Reason, e.rec.Health = state, why, obs
	e.mu.Unlock()
	return e.save(ctx)
}

// anyDegraded reports whether a cluster health is degraded unexpectedly.
func (e *Engine) anyDegraded() bool {
	return slices.ContainsFunc(e.healths, func(h *health) bool {
		_, ok := h.degraded()
		return ok
	})
}

// longestSettle is the longest settle of the run's cluster healths.
func (e *Engine) longestSettle() time.Duration {
	var d time.Duration
	for _, h := range e.healths {
		d = max(d, h.settle)
	}
	return d
}

// gateTimeout is the error of a gate that timed out in a phase that pauses the run on a timeout.
// obs is the gate's last answer. afterActions is set if the gate ran again after the phase's
// actions. The node is already held then, so the run fails and does not pause.
type gateTimeout struct {
	err          error
	obs          HealthObservation
	afterActions bool
}

func (g *gateTimeout) Error() string { return g.err.Error() }
func (g *gateTimeout) Unwrap() error { return g.err }

// gateAnswer returns the last answer of a gate that ended with err, as an observation.
func gateAnswer(err error) HealthObservation {
	if a, ok := errors.AsType[hookAnswer](err); ok && a.resp != nil {
		return observed(a.resp)
	}
	return HealthObservation{Result: "FAILED", Message: err.Error()}
}

// holdAt holds the node for the phase at its safe point. It first pauses while the cluster is
// degraded. If a gate times out in a phase that pauses on this, holdAt pauses, and runs the phase
// again once health has settled, until the pauses have lasted MaxPause. A node that is already held
// does not pause.
func (e *Engine) holdAt(ctx context.Context, n *node, p Phase) error {
	// A node that is already held is not at a safe point, for example if a reboot's hold has
	// activated its image.
	if n.held {
		return e.hold(ctx, n, p)
	}
	where := fmt.Sprintf("before %s's hold", n.name)
	var since time.Time
	for {
		if err := e.safePoint(ctx, where); err != nil {
			return err
		}
		err := e.hold(ctx, n, p)
		gt, timedOut := errors.AsType[*gateTimeout](err)
		if !timedOut || gt.afterActions {
			return err
		}
		if since.IsZero() {
			since = time.Now()
		}
		gt.obs.Since = since
		if err := e.pause(ctx, PausedGateTimeout, gt.obs, where, e.maxPause()-time.Since(since)); err != nil {
			return err
		}
	}
}
