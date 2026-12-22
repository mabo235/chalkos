package chalkctl

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// NotifyContext returns a context for chalkctl's main that signals can end:
//
//   - The first SIGINT, such as Ctrl-C, stops an engine run at its next safe point and prints a
//     message on stderr. If no run listens, it ends the context.
//   - The second SIGINT ends the context.
//   - SIGTERM ends the context at once, because a service manager does not wait for a safe point.
//
// Once the context has ended, the next signal kills the process. stop releases the signals.
func NotifyContext(parent context.Context, stderr io.Writer) (ctx context.Context, stop func()) {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := notifyContext(parent, stderr, sigs)
	release := func() { signal.Stop(sigs) }
	context.AfterFunc(ctx, release)
	return ctx, func() {
		release()
		cancel()
	}
}

// notifyContext is NotifyContext with the signals taken from sigs.
func notifyContext(parent context.Context, stderr io.Writer, sigs <-chan os.Signal) (context.Context, func()) {
	stopper := engine.NewStopper()
	ctx, cancel := context.WithCancel(engine.WithStopper(parent, stopper))
	go func() {
		for first := true; ; first = false {
			select {
			case sig := <-sigs:
				if first && sig != syscall.SIGTERM && stopper.Stop() {
					fmt.Fprintln(stderr, "chalkctl: stopping at the next safe point (press Ctrl-C again to stop now)")
					continue
				}
				cancel()
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return ctx, cancel
}
