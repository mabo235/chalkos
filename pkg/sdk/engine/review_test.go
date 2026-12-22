package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// TestDeliveryWithoutOrderKeepsTheNamedOrder proves that a delivery for a flavor whose order has no
// entries takes one node at a time, in the order in which they were given. Nodes without a
// descriptor are treated the same way.
func TestDeliveryWithoutOrderKeepsTheNamedOrder(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		c, e, _ := acmeLab(t, d, acmeNodes(3, "")...)
		named := []string{"db-3", "db-1", "db-2"}
		rec, err := e.Plan(t.Context(), Request{Kind: KindDeliver, Nodes: named, Named: named, All: c.Cluster().NodeNames(), MaxUnavailable: 3})
		if err != nil {
			t.Fatal(err)
		}
		if got := rec.Plan[0].Waves; !equalWaves(got, [][]string{{"db-3"}, {"db-1"}, {"db-2"}}) {
			t.Errorf("waves %q", got)
		}
	})
}

// TestOnEachGateWaitsForAnUnreadNode proves that an on.each gate does not pass while a node of the
// cluster could not be read. Each retry reads the node again, and the gate passes once it answers.
// If the node stays down, the gate fails at the phase's timeout.
func TestOnEachGateWaitsForAnUnreadNode(t *testing.T) {
	gate := `"phases": {"beforeReboot": {"gates": [{"hook": "quorum", "on": {"each": "role.voter && node.name != target.name"}, "args": {"excluding": "target.name"}}], "timeout": "1m"}}`
	for _, comes := range []bool{true, false} {
		testwait.Bubble(t, func(t *testing.T) {
			d := acmeDescriptor(t, gate)
			nodes := acmeNodes(3, "")
			nodes[2].Down = true
			c, e, out := acmeLab(t, d, nodes...)
			if comes {
				go func() {
					time.Sleep(20 * time.Second)
					unlock := c.Lock()
					defer unlock()
					nodes[2].Down = false
				}()
			}
			_, err := runAll(t, e, acmeUpgrade(c, acmeImage(t, d), "db-1"))
			called := slices.ContainsFunc(callsOf(c, "quorum"), func(call string) bool { return strings.HasPrefix(call, "quorum on db-3") })
			switch {
			case comes && (err != nil || !called):
				t.Errorf("db-3 back: err = %v, quorum on db-3 called %v\n%s", err, called, out)
			case !comes && (err == nil || !strings.Contains(err.Error(), "quorum does not pass on a node the run could not read: db-3")):
				t.Errorf("db-3 down: err = %v", err)
			case !comes && len(reboots(c)) != 0:
				t.Errorf("reboots %q", reboots(c))
			}
		})
	}
}

// TestChangeImageOnlyForAReboot proves that change.image is true only if the run boots the node
// into another image. An upgrade until stage or until activate does not.
func TestChangeImageOnlyForAReboot(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, `"constraints": [{"name": "no-image", "rule": "cluster.nodes.all(n, !n.after.change.image)", "message": "'an image changes'"}]`)
		c, _, _ := acmeLab(t, d, acmeNodes(3, "")...)
		for until, refused := range map[Until]bool{UntilStage: false, UntilActivate: false, UntilReboot: true} {
			_, e, _ := acmeLab(t, d)
			e.Nodes, e.Dial = c, c.Dial
			req := acmeUpgrade(c, acmeImage(t, d), "db-1")
			req.Until = until
			if _, err := e.Plan(t.Context(), req); (err != nil) != refused {
				t.Errorf("until %s: err = %v", until, err)
			}
		}
	})
}

// TestDeliverInstalledDoesNotPauseAHeldNode covers a node that a reboot's hold already holds and
// that turns out to run the run's image. It gets its config without a pause, even if the cluster is
// degraded, because a held node is not at a safe point.
func TestDeliverInstalledDoesNotPauseAHeldNode(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, e, out, d := pauseLab(t, `"phases": {"beforeReboot": {"actions": [{"hook": "drain", "on": "target"}]},
			"beforeDelivery": {"gates": [{"hook": "gate", "on": "target"}]},
			"afterReboot": {"actions": [{"hook": "uncordon", "on": "target", "completion": true}]}}`)
		// During the drain, another run makes db-1 run the run's image. The cluster also becomes
		// degraded, which a look sees while the drain is retried.
		nodes[0].Script = map[string][]string{"drain": {"RETRY 15s", "OK"}}
		c.OnCall = func(hook, node string) {
			if hook != "drain" || node != "db-1" {
				return
			}
			c.OnCall = nil
			nodes[0].Running, nodes[0].Staged, nodes[0].Active = root(2), nil, false
			setHealthy(nodes, false, "db-1")
		}
		req := acmeUpgrade(c, acmeImage(t, d), "db-1")
		req.MaxPause = time.Minute
		rec, err := e.Plan(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.SetDelivery("db-1", &sdk.Delivery{Encoded: config.Encoded{Text: "v2", Version: "v2"}}, ""); err != nil {
			t.Fatal(err)
		}
		ctx, _, err := e.Start(t.Context(), rec)
		if err != nil {
			t.Fatal(err)
		}
		e.Run(ctx)
		if out.index("run: paused: ClusterDegraded at a safe point (before db-1's hold)") >= 0 || !slices.Contains(c.Events(), "apply db-1") {
			t.Errorf("events %q; lines:\n%s", c.Events(), out)
		}
	})
}

// failingClear is a store that fails the save that clears a write's Sent mark.
type failingClear struct {
	MemoryStore
	mu   sync.Mutex
	sent map[string]bool
}

func (s *failingClear) Save(ctx context.Context, rec *Record, version string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent == nil {
		s.sent = map[string]bool{}
	}
	for _, c := range rec.Choices {
		if s.sent[c.Step] && !c.Sent {
			return "", errors.New("the disk is full")
		}
		s.sent[c.Step] = s.sent[c.Step] || c.Sent
	}
	return s.MemoryStore.Save(ctx, rec, version)
}

// TestUnclearedPinStopsTheWrite covers a write whose call never left the client and whose Sent mark
// cannot be cleared. It is not run on another node. The pinned node is asked again, as a resume
// would do.
func TestUnclearedPinStopsTheWrite(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, `"phases": {"beforeReboot": {"actions": [{"hook": "member-remove", "on": {"anyOf": "role.voter && node.name != target.name"}, "args": {"node": "target.name"}}]}}`)
		nodes := acmeNodes(3, "")
		c, e, out := acmeLab(t, d, nodes...)
		// db-2's next call after db-1 is staged does not leave the client.
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindStage && ev.Node == "db-1" {
				nodes[1].Unreached = 1
			}
		}
		e.Store = &failingClear{}
		runAll(t, e, acmeUpgrade(c, acmeImage(t, d), "db-1"))
		if got := callsOf(c, "member-remove"); slices.ContainsFunc(got, func(call string) bool { return strings.HasPrefix(call, "member-remove on db-3") }) {
			t.Errorf("the write ran on another node than its pinned db-2: %q\n%s", got, out)
		}
	})
}

// TestHealthCallTimeout proves that a health hook that never answers ends at the client's call
// timeout. The look then asks the next node of on.anyOf.
func TestHealthCallTimeout(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, _, h, _ := healthLab(t, "")
		unlock := c.Lock()
		nodes[0].Script = map[string][]string{"health": {"HANG"}}
		unlock()
		start := time.Now()
		ok, obs, _ := h.look(t.Context())
		if !ok || time.Since(start) != client.CallTimeout {
			t.Errorf("look = %v, %+v after %v, want OK from db-2 after %v", ok, obs, time.Since(start), client.CallTimeout)
		}
	})
}

// TestStopBeforeTheFirstSettle proves that a stop requested before the run settles for its first
// wave stops it there, whatever the settle finds.
func TestStopBeforeTheFirstSettle(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, _, e, out, d := pauseLab(t, drainAndUncordon)
		s := NewStopper()
		s.Stop()
		rec, err := runIn(WithStopper(t.Context(), s), e, acmeUpgrade(c, acmeImage(t, d)))
		if stopped, ok := errors.AsType[*StoppedError](err); !ok || stopped.At != "before db-1" || rec.State != Stopped {
			t.Fatalf("err = %v\n%s", err, out)
		}
		if got := c.Events(); slices.ContainsFunc(got, func(ev string) bool { return strings.HasPrefix(ev, "stage") }) {
			t.Errorf("events %q", got)
		}
	})
}

// TestPauseEndsAtItsLimitAlsoWhenHealthSettlesThen covers a pause whose limit ends at the same
// moment as the settle. The run must stop as Paused and not resume. The bubble may order the two
// events either way, and the result must be the same.
func TestPauseEndsAtItsLimitAlsoWhenHealthSettlesThen(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		_, _, e, h, _ := healthLab(t, "")
		e.rec = &Record{ID: "lab-1"}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go h.run(ctx)
		synctest.Wait()
		// Health is OK throughout. The pause's settle therefore ends with the look a minute after
		// its start, at the same moment as its limit.
		err := e.pause(ctx, PausedGateTimeout, HealthObservation{Result: "DENIED"}, "before db-1's hold", time.Minute)
		if _, ok := errors.AsType[*PausedError](err); !ok || e.rec.State != Paused {
			t.Errorf("err = %v, record %s", err, e.rec.State)
		}
	})
}

// TestPauseWaitsForEveryHealthAgain proves that a pause ends only once all cluster healths are
// settled together. If one degrades while another settles, the pause waits for it again.
func TestPauseWaitsForEveryHealthAgain(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		_, _, e, h1, _ := healthLab(t, "")
		h2 := newHealth(e, h1.p)
		h1.settle, h2.settle = 0, 0
		e.healths = []*health{h1, h2}
		e.rec = &Record{ID: "lab-1"}
		denied := HealthObservation{Result: "DENIED", Reason: "acmedb/LAGGING"}
		h1.note(time.Now(), false, denied, nil)
		h2.note(time.Now(), false, denied, nil)
		done := make(chan error, 1)
		time.Sleep(time.Second)
		go func() { done <- e.pause(t.Context(), PausedDegraded, denied, "after db-1", time.Hour) }()
		synctest.Wait()
		time.Sleep(time.Second)
		h1.note(time.Now(), true, HealthObservation{Result: "OK"}, nil)
		synctest.Wait()
		h1.note(time.Now(), false, denied, nil)
		h2.note(time.Now(), true, HealthObservation{Result: "OK"}, nil)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the pause ended with %v while h1 is degraded", err)
		default:
		}
		time.Sleep(time.Second)
		h1.note(time.Now(), true, HealthObservation{Result: "OK"}, nil)
		if err := <-done; err != nil || e.rec.State != Running {
			t.Errorf("err = %v, record %s", err, e.rec.State)
		}
	})
}

// TestSettleOfTwoHealthsTogether proves that the settle after a wave starts at the same point for
// every cluster health. Two healthy ones therefore settle in one settle time, not two.
func TestSettleOfTwoHealthsTogether(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		_, _, e, h1, _ := healthLab(t, "")
		h2 := newHealth(e, h1.p)
		e.healths = []*health{h1, h2}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go h1.run(ctx)
		go h2.run(ctx)
		time.Sleep(time.Minute)
		start := time.Now()
		if err := e.settle(ctx, "after db-1"); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited > 70*time.Second {
			t.Errorf("settled after %v, want a minute", waited)
		}
	})
}

// waveNodes adds a node to the run's current wave during the node's status call. This simulates a
// wave that starts while a look asks the node.
type waveNodes struct {
	c    *simnode.Cluster
	e    *Engine
	node string
}

func (w waveNodes) Cluster() flavor.Cluster { return w.c.Cluster() }

func (w waveNodes) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return flavor.ViaFirst(ctx, w.Call, names, next, fn)
}

func (w waveNodes) Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error {
	if node == w.node {
		w.e.mu.Lock()
		w.e.rec.Current = []string{node}
		w.e.mu.Unlock()
		return flavor.Named(node, errors.New("connection refused"))
	}
	return w.c.Call(ctx, node, fn)
}

// TestHealthDoesNotCountANodeTheWaveTook proves that a node is not counted as unhealthy if a wave
// took it while a look was asking it.
func TestHealthDoesNotCountANodeTheWaveTook(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, _, e, h, _ := healthLab(t, "")
		e.rec = &Record{ID: "lab-1"}
		e.Nodes = waveNodes{c, e, "db-3"}
		if obs, ok := h.nodes(t.Context()); !ok {
			t.Errorf("nodes = %+v", obs)
		}
	})
}
