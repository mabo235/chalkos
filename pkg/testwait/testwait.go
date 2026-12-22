// Package testwait waits in tests for something that another goroutine does.
//
// Eventually waits for a condition in real time. Use it in tests with real I/O or other processes,
// such as servers, sockets and child processes, where the clock cannot be faked.
//
// Bubble runs a test in a synctest bubble with a fake clock. Use it if everything the test waits
// for is inside the process, such as timers, channels and polling loops. A sleep then takes no real
// time, and synctest.Wait waits until every other goroutine in the bubble is blocked.
//
// The package is exported so that flavors outside chalkos can use it in their tests.
package testwait

import (
	"testing"
	"testing/synctest"
	"time"
)

// Eventually calls check until it returns true. The test fails if that takes longer than a minute.
// The pause between calls starts at a millisecond and doubles up to 100ms.
func Eventually(t testing.TB, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for pause := time.Millisecond; !check(); pause = min(2*pause, 100*time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: it does not hold after a minute", what)
		}
		time.Sleep(pause)
	}
}

// Bubble runs f in a synctest bubble. Its clock starts at the real time, so that certificates the
// test issues or reads are valid. Waiting for time to pass takes no real time. f must not call
// t.Run or t.Parallel. A test with subtests must call Bubble in each subtest.
func Bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		f(t)
	})
}
