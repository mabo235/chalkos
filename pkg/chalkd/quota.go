package chalkd

import (
	"context"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// limits are how many calls of a kind may run at once. network is the limit for all network clients
// together, and each client certificate gets half of it. console is a separate limit for the
// console's socket. A single client can therefore not lock out the others, and the network's
// clients cannot lock out the person at the console.
type limits struct {
	network, console int
	// what describes the calls, such as "log streams are open". remedy says what the caller can do
	// about a refusal.
	what, remedy string
}

var (
	logLimits        = limits{network: maxLogStreams, console: 2, what: "log streams are open", remedy: "close one first"}
	diagnosticLimits = limits{network: maxDiagnosticRuns, console: 1, what: "diagnostics run", remedy: "wait for one to end"}
)

// quota counts the running calls of a kind by where they come from.
type quota struct {
	mu               sync.Mutex
	network, console int
	byPeer           map[string]int
}

// take takes a slot for the call of ctx, or refuses it with ResourceExhausted. release frees the
// slot and may be called more than once.
func (q *quota) take(ctx context.Context, l limits) (release func(), err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if onConsole(ctx) {
		if q.console >= l.console {
			return nil, rpc.Errorf(connect.CodeResourceExhausted, "%d %s on the console already; %s", q.console, l.what, l.remedy)
		}
		q.console++
		return sync.OnceFunc(func() { q.release(&q.console, "") }), nil
	}
	if q.network >= l.network {
		return nil, rpc.Errorf(connect.CodeResourceExhausted, "%d %s already; %s", q.network, l.what, l.remedy)
	}
	// A call without a certificate, which AnyClient allows, has no limit per client.
	peer := ""
	if cert := rpc.Peer(ctx); cert != nil {
		peer = pki.Fingerprint(cert.Raw)
		if q.byPeer[peer] >= max(l.network/2, 1) {
			return nil, rpc.Errorf(connect.CodeResourceExhausted, "%d %s for this client certificate already, as many as one client may have; %s", q.byPeer[peer], l.what, l.remedy)
		}
		if q.byPeer == nil {
			q.byPeer = map[string]int{}
		}
		q.byPeer[peer]++
	}
	q.network++
	return sync.OnceFunc(func() { q.release(&q.network, peer) }), nil
}

// release frees a slot in count, and one of peer if peer is not empty.
func (q *quota) release(count *int, peer string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	*count--
	if peer == "" {
		return
	}
	if q.byPeer[peer]--; q.byPeer[peer] == 0 {
		delete(q.byPeer, peer)
	}
}

// running returns how many calls run on the network and the console together.
func (q *quota) running() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.network + q.console
}
