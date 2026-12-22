package engine

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// clusterHealth is a descriptor's cluster health. It runs the health hook on a voter, whose facts
// must say healthy. It looks every 10s and settles for 1m.
const clusterHealth = `"health": {"cluster": [{"hook": "health", "on": {"anyOf": "role.voter"}}], "expect": "facts.healthy", "settle": "1m", "interval": "10s"}`

// setHealthy sets the health hook's fact healthy to ok and lists the nodes in down.
func setHealthy(nodes []*simnode.Node, ok bool, down ...string) {
	list := []any{}
	for _, name := range down {
		list = append(list, name)
	}
	for _, n := range nodes {
		n.HookFacts = map[string]map[string]any{"health": {"healthy": ok, "down": list}}
	}
}

// healthLab is acmeLab with three healthy nodes and the given descriptor fields. It adds
// clusterHealth unless the fields already define health. An upgrade of every node is planned, and
// the returned health is the run's.
func healthLab(t *testing.T, fields string) (*simnode.Cluster, []*simnode.Node, *Engine, *health, *lines) {
	t.Helper()
	if !strings.Contains(fields, `"health"`) {
		fields = strings.TrimSuffix(clusterHealth+", "+fields, ", ")
	}
	d := acmeDescriptor(t, fields)
	nodes := acmeNodes(3, "")
	setHealthy(nodes, true)
	c, e, out := acmeLab(t, d, nodes...)
	if _, err := e.Plan(t.Context(), acmeUpgrade(c, acmeImage(t, d))); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(e.healths) != 1 {
		t.Fatalf("healths %d, want 1", len(e.healths))
	}
	return c, nodes, e, e.healths[0], out
}

// TestHealthLook proves that a look asks the health hook on the first voter, merges its facts and
// evaluates expect. A denial, an expect that does not hold and a failed hook each count as
// unhealthy.
func TestHealthLook(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, _, h, _ := healthLab(t, "")
		ctx := t.Context()
		if ok, obs, facts := h.look(ctx); !ok || facts["healthy"] != true {
			t.Errorf("look = %v, %+v, %v", ok, obs, facts)
		}
		if got := callsOf(c, "health"); len(got) != 2 || !strings.HasPrefix(got[1], "health on db-1 for db-1") {
			t.Errorf("calls %q, want the plan's and this look's on db-1", got)
		}
		for _, tc := range []struct {
			name   string
			change func()
			want   HealthObservation
		}{
			{"denied", func() { nodes[0].Script = map[string][]string{"health": {"DENIED LAGGING behind"}} },
				HealthObservation{Result: "DENIED", Reason: "acmedb/LAGGING", Message: "behind"}},
			{"expect", func() { setHealthy(nodes, false) },
				HealthObservation{Result: "DENIED", Reason: "chalkos.dev/EXPECT_FAILED", Message: "facts.healthy"}},
			{"failed", func() { nodes[0].Script = map[string][]string{"health": {"FAILED boom"}} },
				HealthObservation{Result: "FAILED", Reason: "chalkos.dev/HOOK_FAILED"}},
		} {
			unlock := c.Lock()
			setHealthy(nodes, true)
			nodes[0].Script = nil
			tc.change()
			unlock()
			ok, obs, _ := h.look(ctx)
			if tc.want.Result == "FAILED" && strings.Contains(obs.Message, "boom") {
				obs.Message = ""
			}
			if ok || obs != tc.want {
				t.Errorf("%s: look = %v, %+v, want %+v", tc.name, ok, obs, tc.want)
			}
		}
	})
}

// TestHealthUnhealthyNodes proves that a look skips a voter it cannot reach. A node outside the
// current wave that is down makes the cluster unhealthy, unless it is tolerated.
func TestHealthUnhealthyNodes(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, _, h, _ := healthLab(t, "")
		unlock := c.Lock()
		nodes[0].Down = true
		unlock()
		ok, obs, _ := h.look(t.Context())
		if want := (HealthObservation{Result: "DENIED", Reason: "chalkos.dev/NODES_UNHEALTHY", Message: "db-1 is unreachable; 0 tolerated"}); ok || obs != want {
			t.Errorf("look = %v, %+v, want %+v", ok, obs, want)
		}
		if got := callsOf(c, "health"); !strings.HasPrefix(got[len(got)-1], "health on db-2") {
			t.Errorf("calls %q, want the last on db-2", got)
		}
		c, nodes, _, h, _ = healthLab(t, `"health": {"cluster": [{"hook": "health", "on": {"anyOf": "role.voter"}}], "tolerate": {"maxUnhealthyNodes": 1}}`)
		unlock = c.Lock()
		nodes[2].Down = true
		unlock()
		if ok, obs, _ := h.look(t.Context()); !ok {
			t.Errorf("look with one node down of one tolerated = %+v", obs)
		}
	})
}

// TestHealthAwaitSettled proves that awaitSettled returns once looks were OK for the settle time of
// 1m, which is seven looks 10s apart. A denial in between starts the minute again, and degraded
// reports it meanwhile.
func TestHealthAwaitSettled(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, _, h, _ := healthLab(t, "")
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.run(ctx)
		}()
		if err := h.awaitSettled(ctx, start); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != time.Minute {
			t.Errorf("settled after %v, want 1m", waited)
		}
		unlock := c.Lock()
		nodes[0].Script = map[string][]string{"health": {"DENIED LAGGING behind"}}
		unlock()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		obs, degraded := h.degraded()
		if !degraded || obs.Reason != "acmedb/LAGGING" || !obs.Since.Equal(time.Now()) {
			t.Errorf("degraded = %+v, %v", obs, degraded)
		}
		unlock = c.Lock()
		nodes[0].Script = nil
		unlock()
		start = time.Now()
		if err := h.awaitSettled(ctx, start); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 70*time.Second {
			t.Errorf("settled again after %v, want 1m10s: the next look, then a minute", waited)
		}
		cancel()
		<-done
	})
}

// TestHealthKeepsFactsBeforeAFailure proves that an on.each health hook keeps the facts of the
// nodes that answered before one failed.
func TestHealthKeepsFactsBeforeAFailure(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c, nodes, _, h, _ := healthLab(t, `"health": {"cluster": [{"hook": "health", "on": {"each": "role.voter"}}]}`)
		unlock := c.Lock()
		setHealthy(nodes, false, "db-1")
		nodes[1].Script = map[string][]string{"health": {"FAILED boom"}}
		unlock()
		ok, obs, facts := h.look(t.Context())
		if ok || obs.Result != "FAILED" || facts["healthy"] != false || len(facts["down"].([]any)) != 1 {
			t.Errorf("look = %v, %+v, %v", ok, obs, facts)
		}
	})
}

// TestHealthWindowBounds proves that a window does not cover a look that started before it opened
// or after its limit. Once the limit has passed, an earlier look is no longer covered either, even
// if no newer look has finished.
func TestHealthWindowBounds(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		_, _, _, h, _ := healthLab(t, "")
		before := time.Now()
		time.Sleep(time.Second)
		h.open("db-1", "beforeReboot", &orchestration.ExpectDegraded{When: "true", For: orchestration.Duration(time.Minute)})
		obs := HealthObservation{Result: "DENIED", Reason: "acmedb/LAGGING"}
		h.note(before, false, obs, map[string]any{})
		if _, degraded := h.degraded(); !degraded {
			t.Error("a look from before the window was excused")
		}
		h.note(time.Now(), false, obs, map[string]any{})
		if _, degraded := h.degraded(); degraded {
			t.Error("a look within the window was not excused")
		}
		time.Sleep(2 * time.Minute)
		if _, degraded := h.degraded(); !degraded {
			t.Error("the look stays excused after the window's limit")
		}
	})
}
