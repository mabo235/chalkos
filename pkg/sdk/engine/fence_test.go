package engine

import (
	"context"
	"errors"
	"maps"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// fenceNode keeps a fence as chalkd does. Fence raises it to the call's token. It refuses an older
// token, or an equal one from another executor, with STALE_FENCE. The fields change this behaviour:
//
//   - statusErr fails Status, and sectionErrs lists sections that Status could not read.
//   - fenceErr fails Fence, on its first fenceErrCalls calls, or on every call if that is zero.
//   - takeOver is stored after a successful Fence call, as if another executor had raised the node
//     meanwhile.
//   - fenceCalls counts the Fence calls.
type fenceNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	mu            sync.Mutex
	fence         *nodev1.Fence
	statusErr     error
	sectionErrs   []*nodev1.SectionError
	fenceErr      error
	fenceErrCalls int
	takeOver      *nodev1.Fence
	fenceCalls    int
	// trust is the trust generation that Status reports, or none if zero. A successful Fence call
	// changes it to trustAfterFence if that is set, as if a trust update had arrived meanwhile.
	trust, trustAfterFence uint64
	// UpdateTrust stores the bundle's generation in trust, or fails with trustErr. updates lists
	// the fences its calls carried, in order.
	trustErr error
	updates  []string
}

func (n *fenceNode) UpdateTrust(ctx context.Context, req *nodev1.UpdateTrustRequest) (*nodev1.UpdateTrustResponse, error) {
	info, _ := connect.CallInfoForServerContext(ctx)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.updates = append(n.updates, info.RequestHeader().Get(client.FenceHeader))
	if n.trustErr != nil {
		return nil, n.trustErr
	}
	n.trust = max(n.trust, req.GetTrust().GetGeneration())
	return &nodev1.UpdateTrustResponse{State: &nodev1.TrustState{Cluster: "lab", Generation: n.trust}}, nil
}

func (n *fenceNode) Status(context.Context, *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.statusErr != nil {
		return nil, n.statusErr
	}
	resp := &nodev1.StatusResponse{Fence: n.fence, Errors: n.sectionErrs}
	if n.trust != 0 {
		resp.TrustState = &nodev1.TrustState{Cluster: "lab", Generation: n.trust}
	}
	return resp, nil
}

func (n *fenceNode) Fence(ctx context.Context, _ *nodev1.FenceRequest) (*nodev1.FenceResponse, error) {
	info, _ := connect.CallInfoForServerContext(ctx)
	f, err := client.ParseFence(info.RequestHeader().Get(client.FenceHeader))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	f.Executor = info.RequestHeader().Get(client.ExecutorHeader)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fenceCalls++
	if n.fenceErr != nil && (n.fenceErrCalls == 0 || n.fenceCalls <= n.fenceErrCalls) {
		return nil, n.fenceErr
	}
	if n.fence != nil && (f.Generation < n.fence.Generation || f.Generation == n.fence.Generation && f.Executor != n.fence.Executor) {
		accepted := client.Fence{Cluster: n.fence.Cluster, Generation: n.fence.Generation}.String()
		detail, _ := client.NewReasonDetail(reason.StaleFence, map[string]string{"fence": f.String(), "accepted": accepted})
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "fence %s is older than %s", f, accepted).WithDetail(detail)
	}
	if n.fence == nil || f.Generation > n.fence.Generation {
		n.fence = &nodev1.Fence{Cluster: f.Cluster, Generation: f.Generation, Executor: f.Executor}
	}
	resp := &nodev1.FenceResponse{Fence: n.fence}
	if n.takeOver != nil {
		n.fence = n.takeOver
	}
	if n.trustAfterFence != 0 {
		n.trust = n.trustAfterFence
	}
	return resp, nil
}

// fenceNodes are fake nodes by name, served on Unix sockets. Nothing serves the socket of a name in
// down.
type fenceNodes struct {
	nodes map[string]*fenceNode
	paths map[string]string
}

func serveFenceNodes(t *testing.T, names []string, down ...string) *fenceNodes {
	t.Helper()
	n := &fenceNodes{nodes: map[string]*fenceNode{}, paths: map[string]string{}}
	dir := t.TempDir()
	for _, name := range names {
		path := filepath.Join(dir, name+".sock")
		n.paths[name] = path
		if slices.Contains(down, name) {
			continue
		}
		node := &fenceNode{}
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		server := connect.NewServer()
		nodev1connect.RegisterNodeServiceHandler(server, node)
		mux := http.NewServeMux()
		connecthttp.Mount(mux, server)
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		n.nodes[name] = node
	}
	return n
}

func (n *fenceNodes) Cluster() flavor.Cluster {
	return testCluster{names: slices.Sorted(maps.Keys(n.paths))}
}

func (n *fenceNodes) Call(ctx context.Context, name string, fn func(conn *client.Conn) error) error {
	conn := client.DialSocket(n.paths[name])
	defer conn.Close()
	return flavor.Named(name, fn(conn))
}

func (n *fenceNodes) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return flavor.ViaFirst(ctx, n.Call, names, next, fn)
}

// raise raises the node's fence to the token, as another executor would.
func (n *fenceNodes) raise(t *testing.T, name, cluster string, generation uint64) {
	t.Helper()
	ctx := client.WithFence(context.Background(), client.Fence{Cluster: cluster, Generation: generation, Executor: "chalkctl/alice@x1"})
	if err := n.Call(ctx, name, func(conn *client.Conn) error {
		_, err := conn.Fence(ctx, &nodev1.FenceRequest{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// testCluster is a cluster with these node names and no documents. partial means that it has no
// cluster files.
type testCluster struct {
	names   []string
	partial bool
}

func (c testCluster) Name() string                                { return "lab" }
func (c testCluster) Partial() bool                               { return c.partial }
func (c testCluster) NodeNames() []string                         { return c.names }
func (c testCluster) Documents(string) ([]config.Document, error) { return nil, nil }

// TestTake proves that Take uses a generation one above the record's fence and every fence it
// reads. It raises the nodes in raise to it, saves it as the record's fence and reports the nodes
// whose fence was newer than the record's. Unreachable nodes are left out.
func TestTake(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"cp1", "w1", "w2"}, "w2")
	n.raise(t, "w1", "lab", 5)
	store := &MemoryStore{}
	store.Save(ctx, &Record{APIVersion: APIVersion, Cluster: "lab", Fence: RecordFence{Cluster: "lab", Generation: 3}}, "")
	all := []string{"cp1", "w1", "w2"}
	counted := &countingNodes{fenceNodes: n, calls: map[string]int{}}
	fctx, taken, err := Take(ctx, store, counted, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: all, Raise: all})
	if err != nil {
		t.Fatal(err)
	}
	if taken.Fence != (client.Fence{Cluster: "lab", Generation: 6, Executor: "chalkctl/bob@y2"}) {
		t.Errorf("took %+v, want lab/6", taken.Fence)
	}
	if f, ok := client.FenceOf(fctx); !ok || f.Generation != 6 {
		t.Errorf("the context carries %+v", f)
	}
	if len(taken.Newer) != 1 || taken.Newer[0].Node != "w1" || taken.Newer[0].Fence.GetExecutor() != "chalkctl/alice@x1" {
		t.Errorf("newer %+v", taken.Newer)
	}
	if len(taken.Read) != 1 || taken.Read[0].Node != "w1" {
		t.Errorf("read %+v", taken.Read)
	}
	for _, name := range []string{"cp1", "w1"} {
		if f := n.nodes[name].fence; f.GetGeneration() != 6 {
			t.Errorf("%s holds %v", name, f)
		}
	}
	if rec, _, _ := store.Load(ctx); rec.Fence != (RecordFence{Cluster: "lab", Generation: 6, Executor: "chalkctl/bob@y2"}) {
		t.Errorf("the record's fence %+v", rec.Fence)
	}
	// w2 did not answer the read, so it is not dialled again. w1 is read, raised and read back.
	if counted.calls["w2"] != 1 || counted.calls["w1"] != 3 {
		t.Errorf("calls %v", counted.calls)
	}
}

// A caller that records the token for every node cannot rely on its first
// write to catch up a missed raise. A delivery can be a no-op on that node.
func TestTakeRequiresAll(t *testing.T) {
	all := []string{"cp1", "cp2"}
	n := serveFenceNodes(t, all, "cp2")
	_, _, err := Take(t.Context(), &MemoryStore{}, n, TakeRequest{
		Cluster: "lab", Executor: "operator", Read: all, Raise: all, RequireAll: true,
	})
	if e, ok := errors.AsType[*flavor.NodeError](err); !ok || e.Node != "cp2" {
		t.Errorf("incomplete read returned %v, want the missing node", err)
	}
	if n.nodes["cp1"].fence != nil {
		t.Error("raised a fence after an incomplete read")
	}
}

func TestTakeRequiresConfirmation(t *testing.T) {
	all := []string{"cp1"}
	n := serveFenceNodes(t, all, "cp1")
	_, _, err := Take(t.Context(), &MemoryStore{}, n, TakeRequest{
		Cluster: "lab", Executor: "operator", Raise: all, RequireAll: true,
	})
	if e, ok := errors.AsType[*flavor.NodeError](err); !ok || e.Node != "cp1" {
		t.Errorf("incomplete confirmation returned %v, want the missing node", err)
	}
}

// countingNodes counts the calls to each node.
type countingNodes struct {
	*fenceNodes
	mu    sync.Mutex
	calls map[string]int
}

func (c *countingNodes) Call(ctx context.Context, name string, fn func(conn *client.Conn) error) error {
	c.mu.Lock()
	c.calls[name]++
	c.mu.Unlock()
	return c.fenceNodes.Call(ctx, name, fn)
}

// TestTakeOneOff proves that a one-off command raises no node itself. Without a record or a given
// name, the cluster is the one in the nodes' fences, or else "default".
func TestTakeOneOff(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Read: []string{"n1"}})
	if err != nil || taken.Fence.String() != "default/1" {
		t.Fatalf("took %v, %v", taken.Fence, err)
	}
	if f := n.nodes["n1"].fence; f != nil {
		t.Errorf("a one-off raised %v", f)
	}
	n.raise(t, "n1", "edge", 9)
	if _, taken, err = Take(ctx, &MemoryStore{}, n, TakeRequest{Read: []string{"n1"}}); err != nil || taken.Fence.String() != "edge/10" {
		t.Errorf("took %v, %v", taken.Fence, err)
	}
}

// TestTakeFindsANewerFence proves that Take fails if a node has a newer fence by the time Take
// raises it.
func TestTakeFindsANewerFence(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	// The read finds no fence. The node takes lab/50 before the raise, as if from another run.
	raced := &racingNodes{fenceNodes: n, t: t}
	_, _, err := Take(ctx, &MemoryStore{}, raced, TakeRequest{Cluster: "lab", Read: []string{"n1"}, Raise: []string{"n1"}})
	if !client.IsReason(err, reason.StaleFence) {
		t.Errorf("err = %v, want STALE_FENCE", err)
	}
	if accepted, ok := Fenced(err); !ok || accepted != "lab/50" {
		t.Errorf("Fenced = %q, %v", accepted, ok)
	}
}

// TestNewestFence proves that NewestFence finds the cluster's newest fence. It skips nodes without
// a fence, nodes with another cluster's fence and nodes that do not answer.
func TestNewestFence(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2", "n3", "n4"})
	n.raise(t, "n1", "lab", 5)
	n.raise(t, "n2", "lab", 6)
	n.raise(t, "n3", "other", 9)
	o, ok := NewestFence(ctx, n, []string{"n1", "n2", "n3", "n4", "gone"}, "lab")
	if !ok || o.Node != "n2" || o.Fence.GetGeneration() != 6 {
		t.Errorf("NewestFence = %+v, %v; want n2 at lab/6", o, ok)
	}
	if o, ok := NewestFence(ctx, n, []string{"n3", "n4"}, "lab"); ok {
		t.Errorf("NewestFence of nodes without a fence of lab = %+v", o)
	}
}

// racingNodes raises n1 to lab/50 just before it passes on the first call with a fence.
type racingNodes struct {
	*fenceNodes
	t     *testing.T
	raced bool
}

func (r *racingNodes) Call(ctx context.Context, name string, fn func(conn *client.Conn) error) error {
	if f, ok := client.FenceOf(ctx); ok && !r.raced && f.Generation < 50 {
		r.raced = true
		r.raise(r.t, name, "lab", 50)
	}
	return r.fenceNodes.Call(ctx, name, fn)
}

// TestSeed proves that Seed carries the record's fence unchanged, with the executor in it, or the
// given one if it has none. Without a record it adds nothing.
func TestSeed(t *testing.T) {
	ctx := context.Background()
	if Seed(ctx, nil, "x") != ctx {
		t.Error("seeded without a record")
	}
	got := Seed(ctx, &Record{APIVersion: APIVersion, Fence: RecordFence{Cluster: "lab", Generation: 7}}, "x")
	if f, ok := client.FenceOf(got); !ok || f.String() != "lab/7" || f.Executor != "x" {
		t.Errorf("seeded %v", f)
	}
	got = Seed(ctx, &Record{APIVersion: APIVersion, Fence: RecordFence{Cluster: "lab", Generation: 7, Executor: "chalkctl/alice@x1#3f9a"}}, "x")
	if f, _ := client.FenceOf(got); f.Executor != "chalkctl/alice@x1#3f9a" {
		t.Errorf("seeded %v", f)
	}
}

// TestTakeRacingExecutors covers two executors that take the same generation because they read the
// same fences. The first one to raise the nodes continues, and the other stops with STALE_FENCE. An
// executor that raises its own generation again continues.
func TestTakeRacingExecutors(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2"})
	all := []string{"n1", "n2"}
	// Neither executor reads the nodes, so both take lab/1, as if they had read at the same time.
	take := func(executor string) error {
		_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: executor, Raise: all})
		return err
	}
	if err := take("chalkctl/alice@x1#3f9a"); err != nil {
		t.Fatal(err)
	}
	err := take("chalkctl/bob@y2#77c1")
	if accepted, ok := Fenced(err); !ok || accepted != "lab/1" {
		t.Errorf("the second executor: %v, want it fenced by lab/1", err)
	}
	if err := take("chalkctl/alice@x1#3f9a"); err != nil {
		t.Errorf("the first executor again: %v", err)
	}
	for _, name := range all {
		if f := n.nodes[name].fence; f.GetExecutor() != "chalkctl/alice@x1#3f9a" {
			t.Errorf("%s holds %v", name, f)
		}
	}
}

// TestTakeRefusesTheLastGeneration proves that Take fails, before it saves a token, if a node
// already has the last possible generation.
func TestTakeRefusesTheLastGeneration(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.raise(t, "n1", "lab", math.MaxUint64)
	store := &MemoryStore{}
	_, _, err := Take(ctx, store, n, TakeRequest{Cluster: "lab", Read: []string{"n1"}})
	if err == nil || !strings.Contains(err.Error(), "n1 holds fence lab/18446744073709551615, the last generation") {
		t.Errorf("err = %v", err)
	}
	if rec, _, _ := store.Load(ctx); rec != nil {
		t.Errorf("saved %+v", rec)
	}
}

// TestTakeNamesNodesItCouldNotRead proves that a node that answers but whose fence cannot be read
// appears in Taken.Unread and is not raised.
func TestTakeNamesNodesItCouldNotRead(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2", "n3"}, "n3")
	n.nodes["n2"].statusErr = connect.NewError(connect.CodePermissionDenied, "Status needs the reader role")
	all := []string{"n1", "n2", "n3"}
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: all, Raise: all})
	if err != nil {
		t.Fatal(err)
	}
	if len(taken.Unread) != 1 || taken.Unread["n2"] == nil || !strings.Contains(taken.Unread["n2"].Error(), "reader role") {
		t.Errorf("unread %v", taken.Unread)
	}
	if f := n.nodes["n2"].fence; f != nil {
		t.Errorf("raised n2 to %v", f)
	}
}

// TestTakeNamesNodesWhoseFenceSectionFailed proves that a node that reports its fence section as
// unreadable appears in Taken.Unread with the reason and is not raised.
func TestTakeNamesNodesWhoseFenceSectionFailed(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2"})
	n.nodes["n2"].sectionErrs = []*nodev1.SectionError{{Section: "fence", Message: "reading /var/lib/chalkos/fence: permission denied"}}
	all := []string{"n1", "n2"}
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: all, Raise: all})
	if err != nil {
		t.Fatal(err)
	}
	if len(taken.Unread) != 1 || taken.Unread["n2"] == nil || !strings.Contains(taken.Unread["n2"].Error(), "permission denied") {
		t.Errorf("unread %v", taken.Unread)
	}
	if f := n.nodes["n2"].fence; f != nil {
		t.Errorf("raised n2 to %v", f)
	}
	if f := n.nodes["n1"].fence; f.GetGeneration() != 1 {
		t.Errorf("n1 holds %v", f)
	}
}

// TestTakeFailsWhenANodeCannotTakeTheFence proves that Take fails if a node answers but cannot take
// the fence, because it would still accept the previous executor. A node that does not answer is
// left out.
func TestTakeFailsWhenANodeCannotTakeTheFence(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2", "n3"}, "n3")
	n.nodes["n2"].fenceErr = connect.NewError(connect.CodeInternal, "writing the fence: no space left on device")
	all := []string{"n1", "n2", "n3"}
	_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Raise: all})
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("err = %v, want n2's failure", err)
	}
	if _, ok := Fenced(err); ok {
		t.Errorf("%v reads as STALE_FENCE", err)
	}
}

// fenceCalls returns the number of Fence calls that each node got.
func (n *fenceNodes) fenceCalls() map[string]int {
	calls := map[string]int{}
	for name, node := range n.nodes {
		node.mu.Lock()
		calls[name] = node.fenceCalls
		node.mu.Unlock()
	}
	return calls
}

// TestTakeRefusesANodeOfAnotherCluster proves that a node with another cluster's fence is refused
// before any node is raised. The addresses may reach another cluster's nodes, or the node moved
// without a reinstall.
func TestTakeRefusesANodeOfAnotherCluster(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1", "n2"})
	n.raise(t, "n1", "edge", 7)
	before := n.fenceCalls()
	all := []string{"n1", "n2"}
	_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: all, Raise: all})
	other, ok := errors.AsType[*OtherClusterError](err)
	if !ok {
		t.Fatalf("err = %v, want an *OtherClusterError", err)
	}
	const want = `n1 holds fence edge/7 of another cluster than lab; a node that moves to another cluster is reinstalled first, or its fence is cleared with the console's "Clear the fence" action`
	if other.Error() != want {
		t.Errorf("err = %q, want %q", other.Error(), want)
	}
	if got := n.fenceCalls(); !maps.Equal(got, before) {
		t.Errorf("Fence calls %v, want %v: a node was raised", got, before)
	}
}

// TestTakeWithoutAClusterTakesTheNewestFencesCluster proves that Take uses the cluster of the
// newest fence if none is given, as with a partial cluster.
func TestTakeWithoutAClusterTakesTheNewestFencesCluster(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.raise(t, "n1", "edge", 7)
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	if err != nil || taken.Fence.String() != "edge/8" {
		t.Errorf("took %v, %v", taken.Fence, err)
	}
}

// TestTakeRaisesAgainAFenceThatTimedOut covers a Fence call that timed out and may not have reached
// the node. Take reads the fence back and raises the node again if it still has an older one.
func TestTakeRaisesAgainAFenceThatTimedOut(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.raise(t, "n1", "lab", 3)
	before := n.fenceCalls()["n1"]
	n.nodes["n1"].fenceErr = connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded")
	n.nodes["n1"].fenceErrCalls = before + 1
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.fenceCalls()["n1"] - before; got != 2 {
		t.Errorf("n1 got %d Fence calls, want 2", got)
	}
	if f := n.nodes["n1"].fence; f.GetGeneration() != taken.Fence.Generation || f.GetExecutor() != "chalkctl/bob@y2" {
		t.Errorf("n1 holds %v, want %v", f, taken.Fence)
	}
}

// TestTakeFailsWhenAFenceDoesNotHold proves that Take fails if a node still has an older fence
// after the second raise.
func TestTakeFailsWhenAFenceDoesNotHold(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.nodes["n1"].fence = &nodev1.Fence{Cluster: "lab", Generation: 3, Executor: "chalkctl/b@h#2"}
	n.nodes["n1"].fenceErr = connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded")
	_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	const want = "n1 holds fence lab/3 from chalkctl/b@h#2 after this run raised it to lab/4"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// TestTakeRaisesAgainAnUnfencedNodeWhoseFenceTimedOut proves that Take raises a node again if its
// Fence call timed out and it still reports no fence.
func TestTakeRaisesAgainAnUnfencedNodeWhoseFenceTimedOut(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.nodes["n1"].fenceErr = connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded")
	n.nodes["n1"].fenceErrCalls = 1
	_, taken, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := n.fenceCalls()["n1"]; got != 2 {
		t.Errorf("n1 got %d Fence calls, want 2", got)
	}
	if f := n.nodes["n1"].fence; f.GetGeneration() != taken.Fence.Generation {
		t.Errorf("n1 holds %v, want %v", f, taken.Fence)
	}
}

// TestTakeFailsWhenAnUnfencedNodeTakesNoFence proves that Take fails if a node still has no fence
// after the second raise.
func TestTakeFailsWhenAnUnfencedNodeTakesNoFence(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.nodes["n1"].fenceErr = connect.NewError(connect.CodeDeadlineExceeded, "deadline exceeded")
	_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	const want = "n1 holds no fence after this run raised it to lab/1"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// TestTakeStopsForANewerFenceSeenOnConfirming proves that Take stops as fenced if a node has a
// newer fence when it is read back. Another executor took over, and the error names the newer
// token.
func TestTakeStopsForANewerFenceSeenOnConfirming(t *testing.T) {
	ctx := context.Background()
	n := serveFenceNodes(t, []string{"n1"})
	n.nodes["n1"].takeOver = &nodev1.Fence{Cluster: "lab", Generation: 9, Executor: "chalkctl/alice@x1"}
	_, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/bob@y2", Read: []string{"n1"}, Raise: []string{"n1"}})
	if !errors.Is(err, ErrFenced) {
		t.Fatalf("err = %v, want ErrFenced", err)
	}
	if accepted, ok := Fenced(err); !ok || accepted != "lab/9" {
		t.Errorf("Fenced = %q, %v", accepted, ok)
	}
}

// TestTakeRefusesAStaleStore proves that a command is refused if its secrets file has an older
// trust generation than a node. This happens before anything is saved or raised. An equal or newer
// generation is accepted.
func TestTakeRefusesAStaleStore(t *testing.T) {
	ctx := context.Background()
	all := []string{"node1", "node2", "node3"}
	n := serveFenceNodes(t, all)
	n.nodes["node1"].trust, n.nodes["node2"].trust, n.nodes["node3"].trust = 8, 8, 7
	store := &MemoryStore{}
	_, _, err := Take(ctx, store, n, TakeRequest{Cluster: "lab", Read: all, Raise: all, TrustGeneration: 6, Secrets: "secrets.age"})
	stale, ok := errors.AsType[*StaleStoreError](err)
	if !ok {
		t.Fatalf("Take = %v, want a *StaleStoreError", err)
	}
	want := "the secrets file is stale: trust generation 6 is older than 8, which node1 and node2 hold. A rotation or revocation finished with a newer copy of secrets.age; use that copy. Nothing was delivered"
	if stale.Error() != want {
		t.Errorf("error %q\nwant  %q", stale.Error(), want)
	}
	if rec, _, _ := store.Load(ctx); rec != nil {
		t.Errorf("a refused take saved %+v", rec)
	}
	for _, name := range all {
		if f := n.nodes[name].fence; f != nil {
			t.Errorf("a refused take raised %s to %v", name, f)
		}
	}
	for _, generation := range []uint64{8, 9} {
		if _, _, err := Take(ctx, &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: all, TrustGeneration: generation, Secrets: "secrets.age"}); err != nil {
			t.Errorf("trust generation %d: %v", generation, err)
		}
	}
}

// TestTakeRefusesAStaleStoreOfAnUnreadableFence proves that the trust generation of a node counts
// even if its fence cannot be read, because the status reports them separately.
func TestTakeRefusesAStaleStoreOfAnUnreadableFence(t *testing.T) {
	n := serveFenceNodes(t, []string{"node1"})
	n.nodes["node1"].trust = 8
	n.nodes["node1"].sectionErrs = []*nodev1.SectionError{{Section: "fence", Message: "fence.json: unexpected end of JSON input"}}
	_, _, err := Take(context.Background(), &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: []string{"node1"}, TrustGeneration: 7, Secrets: "secrets.age"})
	if _, ok := errors.AsType[*StaleStoreError](err); !ok {
		t.Errorf("Take = %v, want a *StaleStoreError", err)
	}
}

// TestTakeRefusesNewerTrustOnTheReadBack proves that Take fails if a node reports a newer trust
// generation when its fence is read back than when it was first read.
func TestTakeRefusesNewerTrustOnTheReadBack(t *testing.T) {
	all := []string{"node1", "node2"}
	n := serveFenceNodes(t, all)
	n.nodes["node1"].trust, n.nodes["node2"].trust = 8, 8
	n.nodes["node2"].trustAfterFence = 9
	_, _, err := Take(context.Background(), &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: all, Raise: all, TrustGeneration: 8, Secrets: "secrets.age"})
	stale, ok := errors.AsType[*StaleStoreError](err)
	if !ok {
		t.Fatalf("Take = %v, want a *StaleStoreError", err)
	}
	if !strings.Contains(stale.Error(), "older than 9, which node2 holds") {
		t.Errorf("error %q, want node2's generation 9", stale.Error())
	}
}

// TestTakeGivesTrustToNodesBehind proves that each node of Read with an older trust generation gets
// the request's trust bundle under the token, for example because it missed a revocation. The
// result lists these nodes. A node that already has the generation gets nothing.
func TestTakeGivesTrustToNodesBehind(t *testing.T) {
	all := []string{"node1", "node2", "node3"}
	n := serveFenceNodes(t, all, "node3")
	n.nodes["node1"].trust, n.nodes["node2"].trust = 8, 7
	bundle := &nodev1.TrustBundle{Cluster: "lab", Generation: 8}
	_, taken, err := Take(context.Background(), &MemoryStore{}, n, TakeRequest{Cluster: "lab", Executor: "chalkctl/alice@x1", Read: all, TrustGeneration: 8, Secrets: "secrets.age", Trust: bundle})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(taken.TrustUpdated, []string{"node2"}) || n.nodes["node2"].trust != 8 {
		t.Errorf("updated %v, node2 at %d; want node2 given generation 8", taken.TrustUpdated, n.nodes["node2"].trust)
	}
	if got := n.nodes["node2"].updates; len(got) != 1 || got[0] != taken.Fence.String() {
		t.Errorf("node2's updates carried %q, want the token %s", got, taken.Fence)
	}
	if got := n.nodes["node1"].updates; len(got) != 0 {
		t.Errorf("node1, which holds the generation, got %d updates", len(got))
	}
}

// TestTakeFailsOnARefusedTrustBundle proves that Take fails if a node refuses the bundle, because
// it might refuse it again with every delivery.
func TestTakeFailsOnARefusedTrustBundle(t *testing.T) {
	n := serveFenceNodes(t, []string{"node1"})
	n.nodes["node1"].trust = 7
	n.nodes["node1"].trustErr = connect.NewError(connect.CodeInvalidArgument, "the lists do not verify")
	_, _, err := Take(context.Background(), &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: []string{"node1"}, TrustGeneration: 8, Trust: &nodev1.TrustBundle{Cluster: "lab", Generation: 8}})
	if want := "node1 holds trust generation 7 and refused the secrets file's 8: "; err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), "the lists do not verify") {
		t.Errorf("Take = %v, want %q and the node's refusal", err, want)
	}
}

// TestTakeWithoutAGeneration proves that nothing is checked without a trust generation, as with a
// client file, which has no store.
func TestTakeWithoutAGeneration(t *testing.T) {
	n := serveFenceNodes(t, []string{"node1"})
	n.nodes["node1"].trust = 8
	if _, _, err := Take(context.Background(), &MemoryStore{}, n, TakeRequest{Cluster: "lab", Read: []string{"node1"}}); err != nil {
		t.Error(err)
	}
}
