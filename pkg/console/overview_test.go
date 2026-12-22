package console_test

import (
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/console"
	"github.com/chalkos-dev/chalkos/pkg/console/consoletest"
)

// The Overview shows the output of chalkctl status without the comparisons with the cluster files.
func TestOverview(t *testing.T) {
	tm := consoletest.Start(t, console.New(consoletest.Normal(), consoletest.Options()))
	consoletest.WaitFor(t, tm, "VOLUME")
	consoletest.Snapshot(t, tm)
}

// PgDn scrolls to the part of the status that is below the screen.
func TestOverviewScrolls(t *testing.T) {
	tm := consoletest.Start(t, console.New(consoletest.Normal(), consoletest.Options()))
	consoletest.WaitFor(t, tm, "VOLUME")
	consoletest.Press(tm, "pgdown")
	consoletest.WaitFor(t, tm, "time: synchronised")
	consoletest.Snapshot(t, tm)
}

// When the status can no longer be read, the last good one stays on screen with the error and its
// time. The other panels keep working. The clock is fixed, so the time shown does not depend on how
// many reads happened before the failure.
func TestOverviewFailingSource(t *testing.T) {
	c := consoletest.Normal()
	o := consoletest.Options()
	o.Interval = 50 * time.Millisecond
	tm := consoletest.Start(t, console.New(c, o))
	consoletest.WaitFor(t, tm, "VOLUME")
	c.Set(func(c *consoletest.Client) {
		c.StatusErr = connect.NewError(connect.CodeDeadlineExceeded, "chronyc timed out")
	})
	consoletest.WaitFor(t, tm, "chronyc timed out")
	consoletest.Snapshot(t, tm)
}
