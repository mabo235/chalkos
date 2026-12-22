package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Stopper asks the runs whose context has it to stop at their next safe point. This is between two
// waves, once every node of the current wave was released or its trial has ended.
type Stopper struct {
	mu        sync.Mutex
	stop      chan struct{}
	listening int
}

// NewStopper returns a Stopper on which no stop was requested yet.
func NewStopper() *Stopper { return &Stopper{stop: make(chan struct{})} }

type stopperKey struct{}

// WithStopper returns ctx with s, so that s can stop the runs that use it.
func WithStopper(ctx context.Context, s *Stopper) context.Context {
	return context.WithValue(ctx, stopperKey{}, s)
}

// StopperOf returns the Stopper of ctx, or nil if it has none.
func StopperOf(ctx context.Context) *Stopper {
	s, _ := ctx.Value(stopperKey{}).(*Stopper)
	return s
}

// Stop asks the runs to stop. It reports whether a run is listening, which then stops at its next
// safe point. If it returns false, no run is active, and the caller must end its work in another
// way.
func (s *Stopper) Stop() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	return s.listening > 0
}

// Listen registers a listening run until t ends. It lets a front end in another package test its
// signal handling. A real run listens through Engine.Run.
func (s *Stopper) Listen(t interface{ Cleanup(func()) }) {
	_, done := s.listen()
	t.Cleanup(done)
}

// listen registers a run that listens for the stop until it calls done.
func (s *Stopper) listen() (stopped <-chan struct{}, done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listening++
	return s.stop, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.listening--
	}
}

// StoppedError is the error of Run once a stop request has stopped the run ID. After is the wave
// after which it stopped, for example "w1 and w2". During a pause or a settle, At is the safe point
// instead, for example "before w2's hold".
type StoppedError struct {
	ID, After, At string
}

func (e *StoppedError) Error() string {
	if e.At != "" {
		return fmt.Sprintf("stopped %s %s", e.ID, e.At)
	}
	return fmt.Sprintf("stopped %s after %s", e.ID, e.After)
}

// stopped returns the error of a run that a stop request ended after wave.
func (e *Engine) stopped(wave []string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return &StoppedError{ID: e.rec.ID, After: strs.And(wave)}
}

// Open lists, by node, what a run that failed or stopped at once left open, for example "w2:
// cordoned, staged k8s-metal". This includes nodes that their flavor holds, staged images that were
// not booted yet, and open trials.
func (e *Engine) Open() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.open()
}

// open is Open for a caller that holds the record's lock.
func (e *Engine) open() []string {
	var open []string
	for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
		n := e.nodes[name]
		var what []string
		if n.held && n.member() {
			what = append(what, strings.TrimPrefix(n.heldNote(), "it stays "))
		}
		if r := e.nodeRecord(name); r != nil {
			switch r.State {
			case Staged, Holding, Activating:
				if n.image != nil {
					what = append(what, "staged "+n.image.Name())
				}
			case Trial, Confirming:
				if r.Trial != nil {
					what = append(what, "config "+r.Trial.Version+" on trial until "+r.Trial.Deadline.Format(time.RFC3339))
				}
			}
		}
		if len(what) > 0 {
			open = append(open, name+": "+strings.Join(what, ", "))
		}
	}
	return open
}
