package engine

// The scale benchmarks run the real engine over simnode's simulated cluster in a synctest bubble.
// testdata/scale has three voters, one of them the leader, and workers in waves of ten. Before each
// reboot there are a quorum gate, a leader transfer and a drain, and after it an uncordon. Cluster
// health settles for a minute between waves. Each run builds a new cluster.
//
// Results of 2026-12-06 on a shared laptop (Ryzen 7 7840U, 16 threads), through the repo's test
// wrapper (go test -p 4, memory capped at 8G), as the median of -count=3. Expect noise:
//
//	run              wall     virtual  allocs  bytes    rpc/node  hooks/node
//	upgrade,  10     0.30 s    5 m     1.7 M   0.85 GB    193       43
//	upgrade, 100     25.1 s   14 m     360 M   66 GB      497      104
//	upgrade, 300     362 s    34 m     8.5 G   1.2 TB    1177      244
//	deliver, 100     17.2 s   14 m     128 M   36 GB      492      100
//
// One call (BenchmarkCall) took 32 µs and 120 allocs for Status, 78 µs for Contract, and 132 µs
// and 790 allocs for a hook call. Most of the hook call's allocs came from the fake node parsing
// its hook table.
//
// The CPU time of one 100-node upgrade, from -cpuprofile (91.5 s CPU in 21.3 s wall), was spent as
// follows. Each sample counts for the first class that one of its frames matches:
//
//	the descriptor's roles and CEL variables          49 %
//	(descriptorPolicy.rolesOver, schema.MapJSON, Compiled.EvalOp)
//	GC background                                     27 %
//	scheduler and timers                               8 %
//	gzip of the answers                                7 %
//	connect, net/http, protobuf and the pipe           4 %
//	the rest of the engine                             3 %
//	the fake nodes                                     2 %
//
// The roles and variables made 62 % of the allocated bytes, and gzip 33 %. Two costs grew faster
// than the number of nodes:
//
//   - Each gate's "on" was evaluated over every node with variables that hold the whole cluster.
//     These were rebuilt and copied for each evaluation (N² per gate attempt).
//   - Between waves, health reads every node again at each interval (Info, Contract, facts). This
//     is about 7.6 reads of the cluster per wave.
//
// The connect transport is fast enough. Without the fake nodes' gzip (chalkd answers uncompressed),
// the 100-node upgrade took 18.6 s. With the roles and cluster variables also cached per read of
// the nodes, it took 6.0 s (300 nodes: 73 s, delivery of 100: 4.6 s). The remaining cost was the
// copy of the cluster for each evaluation. An in-memory transport would save at most the
// transport's ~11 % CPU and its share of GC, about a fifth. This would not reach the 1 s budget,
// but less variable building and fewer calls in the engine would.
//
// The engine now makes roles and cluster variables once per read of the nodes, converts only the
// variables that an expression uses, and asks for a contract only of a new image. The same runs
// then took 3.8 s for an upgrade of 100 nodes (400 rpc/node, 16 M allocs), 26.6 s for one of 300
// nodes (940 rpc/node) and 3.5 s for a delivery of 100 nodes. The CPU shares were 2 % for the roles
// and CEL, 33 % for the fake nodes' gzip, 24 % for connect, 17 % for GC and 10 % for the fake
// nodes.
//
// simnode now answers uncompressed, like chalkd, and parses each image's hook table once and not
// per hook call. Results after this change, with those before it in brackets:
//
//	upgrade,  10     0.07 s (0.13 s)
//	upgrade, 100     1.30 s (3.27 s), 1.1 GB (20 GB), 9.4 M allocs (16 M)
//	upgrade, 300     9.1 s (23.7 s)
//	deliver, 100     1.15 s (3.09 s)
//	Status call      22 µs
//	Contract call    27 µs
//	hook call        36 µs (116 µs), 196 allocs (792)
//
// A booting upgrade (BenchmarkUpgradeBooting: 30 to 90 s per reboot, 1 to 40 ms per request) of 100
// nodes takes 1.76 s wall, against 1.43 s for the instant one on the same day. It takes 34 virtual
// minutes against 14, with 412 rpc/node (Status polls while nodes boot) and 85 hooks/node. For 10
// nodes it takes 0.10 s against 0.08 s. The draws are seeded, so every iteration makes the same
// calls.

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simrand"
)

// scaleSizes are the cluster sizes that the scale benchmarks run.
var scaleSizes = []int{10, 100, 300}

// scaleNodes are the cluster sizes that TestScale runs. The default is 10, which takes a fraction
// of a second. "go test -run TestScale -v -args -scale.nodes=10,100,300" logs the others.
var scaleNodes = flag.String("scale.nodes", "10", "the cluster sizes TestScale runs, comma-separated")

// scaleRun is the cost of one run of the scale fixture in a bubble, in calls and virtual time.
type scaleRun struct {
	// Virtual is the run's virtual time. Requests are the requests that the nodes served, by
	// procedure. Hooks are the hook calls that they answered.
	Virtual  time.Duration
	Requests map[string]int
	Hooks    int
}

func (r scaleRun) total() int {
	n := 0
	for _, v := range r.Requests {
		n += v
	}
	return n
}

// scaleFixture returns testdata/scale. Its descriptor has three voters, one of them the leader, and
// workers in waves of ten. Before a reboot there are a quorum gate, a leader transfer and a drain,
// and after it an uncordon. Cluster health settles for a minute.
func scaleFixture(tb testing.TB) (orch, hooks []byte) {
	tb.Helper()
	orch, err := os.ReadFile(filepath.Join("testdata", "scale", "orchestration.json"))
	if err != nil {
		tb.Fatal(err)
	}
	if hooks, err = os.ReadFile(filepath.Join("testdata", "scale", "hooks.json")); err != nil {
		tb.Fatal(err)
	}
	return orch, hooks
}

// booting has the durations for the nodes of a booting run: 30 to 90 s per reboot and 1 to 40 ms
// per request, drawn from seed 1. The ranges come from section 4 of the simulator's design.
var booting = struct{ boot, latency simrand.Range }{
	boot:    simrand.Range{Min: 30 * time.Second, Max: 90 * time.Second},
	latency: simrand.Range{Min: time.Millisecond, Max: 40 * time.Millisecond},
}

// runScale runs kind over a cluster of n nodes of the fixture, in t's bubble, and fails t unless
// the run succeeds. With boots, reboots and requests take time. Otherwise they take none.
func runScale(t *testing.T, kind Kind, orch, hooks []byte, n int, boots bool) scaleRun {
	var nodes []*simnode.Node
	for i := range n {
		name := fmt.Sprintf("db-%03d", i+1)
		nodes = append(nodes, &simnode.Node{
			Name: name, Running: root(1), Version: "v1",
			Facts: map[string]any{"member": i < 3, "leader": i == 1},
		})
	}
	c := simnode.New("scale", orch, hooks, nodes...)
	if boots {
		c.Seed, c.Boot, c.Latency = 1, booting.boot, booting.latency
	}
	var out lines
	e := &Engine{Nodes: c, Executor: "scale", Say: out.say, Warn: out.say, Dial: c.Dial, FrontEnd: testFrontEnd{}}
	all := c.Cluster().NodeNames()
	req := Request{Kind: kind, Nodes: all, All: all}
	if kind == KindUpgrade {
		img := simnode.Image{ImageName: "benchdb-2", Root: root(2), Orchestration: orch, Hooks: hooks}
		c.Images = []simnode.Image{img}
		req.Images = map[string]Image{}
		for _, name := range all {
			req.Images[name] = img
		}
	}
	start := time.Now()
	rec, err := runIn(t.Context(), e, req)
	if err != nil || rec.State != Succeeded {
		t.Fatalf("the %s of %d nodes: %v\n%s", kind, n, err, &out)
	}
	r := scaleRun{Virtual: time.Since(start), Requests: map[string]int{}}
	for _, e := range c.History() {
		switch e.Kind {
		case simnode.KindRequest:
			r.Requests[e.Procedure]++
		case simnode.KindHook:
			r.Hooks++
		}
	}
	return r
}

// benchScale benchmarks kind over n nodes, with one bubble per iteration. It reports the requests
// and hook calls per node and the virtual seconds of a run.
func benchScale(b *testing.B, kind Kind, n int, boots bool) {
	orch, hooks := scaleFixture(b)
	withT(b, func(t *testing.T) {
		var last scaleRun
		for b.Loop() {
			synctest.Test(t, func(t *testing.T) { last = runScale(t, kind, orch, hooks, n, boots) })
		}
		b.ReportMetric(float64(last.total())/float64(n), "rpc/node")
		b.ReportMetric(float64(last.Hooks)/float64(n), "hooks/node")
		b.ReportMetric(last.Virtual.Seconds(), "virtual-s")
	})
}

// withT calls f with a *testing.T, which synctest.Test needs and a benchmark does not have. f runs
// as the only test of a testing.RunTests whose pattern matches any name. RunTests runs its tests
// -count times, but f runs only the first time.
func withT(b *testing.B, f func(t *testing.T)) {
	ran := false
	test := testing.InternalTest{Name: b.Name(), F: func(t *testing.T) {
		if !ran {
			ran = true
			f(t)
		}
	}}
	if !testing.RunTests(func(string, string) (bool, error) { return true, nil }, []testing.InternalTest{test}) {
		b.FailNow()
	}
}

func BenchmarkUpgrade(b *testing.B) {
	for _, n := range scaleSizes {
		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) { benchScale(b, KindUpgrade, n, false) })
	}
}

// BenchmarkUpgradeBooting is BenchmarkUpgrade with reboots and requests that take time.
func BenchmarkUpgradeBooting(b *testing.B) {
	for _, n := range scaleSizes[:2] {
		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) { benchScale(b, KindUpgrade, n, true) })
	}
}

func BenchmarkDeliver(b *testing.B) {
	b.Run("nodes=100", func(b *testing.B) { benchScale(b, KindDeliver, 100, false) })
}

// BenchmarkCall measures one call through the connect transport to a simnode node in a bubble. It
// covers a small answer (Status), the largest answer in an upgrade (Contract, with the descriptor
// and the hook table) and a hook call (the facts hook).
func BenchmarkCall(b *testing.B) {
	orch, hooks := scaleFixture(b)
	const calls = 1000
	for _, c := range []struct {
		name string
		call func(ctx context.Context, conn *client.Conn) error
	}{
		{"Status", func(ctx context.Context, conn *client.Conn) error {
			_, err := conn.Status(ctx, &nodev1.StatusRequest{})
			return err
		}},
		{"Contract", func(ctx context.Context, conn *client.Conn) error {
			_, err := conn.Contract(ctx, &nodev1.ContractRequest{})
			return err
		}},
		{"Hook", func(ctx context.Context, conn *client.Conn) error {
			_, err := hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "facts", Attempt: 1})
			return err
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			withT(b, func(t *testing.T) {
				for b.Loop() {
					synctest.Test(t, func(t *testing.T) {
						cl := simnode.New("call", orch, hooks, &simnode.Node{Name: "db-001", Running: root(1), Facts: map[string]any{"member": true, "leader": true}})
						conn, err := cl.Dial(t.Context(), "db-001")
						if err != nil {
							t.Fatal(err)
						}
						for range calls {
							if err := c.call(t.Context(), conn); err != nil {
								t.Fatal(err)
							}
						}
					})
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*calls), "ns/call")
			})
		})
	}
}

// TestScale runs an upgrade, a booting upgrade and a delivery for each size of -scale.nodes once.
// It logs the wall time, allocations, requests and virtual time, so that a plain test run reports
// them. The benchmarks give steadier numbers.
func TestScale(t *testing.T) {
	orch, hooks := scaleFixture(t)
	type run struct {
		kind  Kind
		n     int
		boots bool
	}
	var runs []run
	for field := range strings.SplitSeq(*scaleNodes, ",") {
		n, err := strconv.Atoi(field)
		if err != nil {
			t.Fatalf("-scale.nodes: %v", err)
		}
		runs = append(runs, run{KindUpgrade, n, false}, run{KindUpgrade, n, true}, run{KindDeliver, n, false})
	}
	for _, c := range runs {
		var r scaleRun
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		synctest.Test(t, func(t *testing.T) { r = runScale(t, c.kind, orch, hooks, c.n, c.boots) })
		wall := time.Since(start)
		runtime.ReadMemStats(&after)
		var procs []string
		for _, p := range slices.Sorted(maps.Keys(r.Requests)) {
			procs = append(procs, fmt.Sprintf("%s %d", p, r.Requests[p]))
		}
		kind := string(c.kind)
		if c.boots {
			kind = "booting " + kind
		}
		t.Logf("%s of %d nodes: %v wall, %v virtual, %d allocs, %d MB, %.1f rpc/node (%s), %.1f hooks/node",
			kind, c.n, wall.Round(time.Millisecond), r.Virtual, after.Mallocs-before.Mallocs,
			(after.TotalAlloc-before.TotalAlloc)>>20, float64(r.total())/float64(c.n), strings.Join(procs, ", "),
			float64(r.Hooks)/float64(c.n))
	}
}
