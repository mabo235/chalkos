// Package renewaltest runs a Renewal in a test's synctest bubble, where the waits between its
// checks pass in fake time. The test can follow each check.
package renewaltest

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkd/renewal"
)

// Run runs r until the test ends. The returned function waits for r's next check and any renewal it
// started, and returns the time of the check. The time between two checks is the wait r chose. Call
// both functions in a synctest bubble.
func Run(t *testing.T, r *renewal.Renewal) (next func() time.Time) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	checks := make(chan time.Time)
	due := r.Due
	r.Due = func(now time.Time) (bool, time.Time, error) {
		select {
		case checks <- now:
		case <-ctx.Done():
		}
		return due(now)
	}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return func() time.Time {
		at := <-checks
		synctest.Wait()
		return at
	}
}
