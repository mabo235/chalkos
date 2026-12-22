package chalkd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
)

// changeWait is how long Reboot and Shutdown wait for a running change of the node before they
// refuse.
const changeWait = 5 * time.Second

// changeHolder records which change holds one of the node's change locks. Reboot, Shutdown and
// Drain use it in their refusals.
type changeHolder struct{ what atomic.Pointer[string] }

// hold records what as the lock's holder. The holder calls it after taking the lock and defers the
// returned function, which clears the record.
func (h *changeHolder) hold(what string) (release func()) {
	h.what.Store(&what)
	return func() { h.what.Store(nil) }
}

// runningChange describes the change that holds s.upgrading or s.mu, if the change recorded itself.
func (s *Server) runningChange() string {
	for _, h := range []*changeHolder{&s.upgradingBy, &s.muBy} {
		if what := h.what.Load(); what != nil {
			return *what
		}
	}
	return "a change of the node"
}

// errGoingDown is returned by lockChanges when the node is going down.
var errGoingDown = errors.New("the node goes down")

// lockChanges takes s.upgrading and s.mu once no change holds them. It gives up when ctx ends or
// the node goes down. It only uses TryLock: handlers that hold s.mu try s.upgrading, so blocking
// could deadlock.
func (s *Server) lockChanges(ctx context.Context) (unlock func(), err error) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if s.goingDown.Load() {
			return nil, errGoingDown
		}
		if s.upgrading.TryLock() {
			if s.mu.TryLock() {
				return func() {
					s.mu.Unlock()
					s.upgrading.Unlock()
				}, nil
			}
			s.upgrading.Unlock()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

// afterChanges calls f, which starts the reboot or shutdown (verb), when no change of the node runs
// and the response has had time to reach the client. It waits up to changeWait for the locks, and
// refuses with ABORTED if a change runs longer. It keeps the locks after f started, so no change
// can begin before the node goes down. If f fails, the locks are released. With force it calls f
// without waiting, which interrupts a running change.
func (s *Server) afterChanges(ctx context.Context, force bool, verb string, f func() error) error {
	if force {
		if err := rpc.FenceStill(ctx); err != nil {
			return err
		}
		s.afterResponse(func() { goDown(verb, f) })
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, changeWait)
	defer cancel()
	unlock, err := s.lockChanges(wait)
	switch {
	case errors.Is(err, errGoingDown):
		return rpc.Errorf(connect.CodeAborted, "the node goes down already")
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return rpc.Errorf(connect.CodeAborted, "%s is running; %s once it ended", s.runningChange(), verb)
	}
	if err := rpc.FenceStill(ctx); err != nil {
		unlock()
		return err
	}
	s.afterResponse(func() {
		if goDown(verb, f) != nil {
			unlock()
			return
		}
		s.goingDown.Store(true)
	})
	return nil
}

// goDown calls f, which starts to reboot or shut down the node (verb), and logs its failure.
func goDown(verb string, f func() error) error {
	err := f()
	if err != nil {
		log.Printf("%s: %v", verb, err)
	}
	return err
}

// Drain waits until no change of the node is running, or ctx ends. chalkd calls it when it no
// longer serves calls. The trial's deadline and the flavor's loops could still start a change then,
// but they end with chalkd's context. Drain releases the locks at once, because holding them would
// keep those loops from ending. If the node is going down, a reboot or shutdown holds the locks and
// no change runs.
func (s *Server) Drain(ctx context.Context) error {
	unlock, err := s.lockChanges(ctx)
	if errors.Is(err, errGoingDown) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s still runs", s.runningChange())
	}
	unlock()
	return nil
}
