package console_test

import (
	"errors"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/console"
	"github.com/chalkos-dev/chalkos/pkg/console/consoletest"
)

// The Network tab shows all links except the loopback, the default routes and the DNS servers.
func TestNetwork(t *testing.T) {
	tm := consoletest.Start(t, console.New(consoletest.Normal(), consoletest.Options()))
	consoletest.WaitFor(t, tm, "healthy")
	consoletest.Press(tm, "2")
	consoletest.WaitFor(t, tm, "DNS servers")
	consoletest.Snapshot(t, tm)
}

// A failing diagnostic shows its error in its part of the tab. The other parts still show their
// data.
func TestNetworkFailingSource(t *testing.T) {
	c := consoletest.Normal()
	c.DiagnosticErrs = map[string]error{
		consoletest.Key("routes", map[string]string{"family": "inet6", "table": "main"}): errors.New("diagnostic routes: exit 2: Error: ipv6 is disabled"),
	}
	tm := consoletest.Start(t, console.New(c, consoletest.Options()))
	consoletest.WaitFor(t, tm, "healthy")
	consoletest.Press(tm, "2")
	consoletest.WaitFor(t, tm, "ipv6 is disabled")
	consoletest.Snapshot(t, tm)
}
