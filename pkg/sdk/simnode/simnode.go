// Package simnode simulates a cluster of chalkd nodes, for the orchestration engine and for tests
// and simulators built on it. Each node answers the node API and HookService over the real connect
// client and server, but in the same process. A run therefore works inside a testing/synctest
// bubble, and its waits take no real time.
//
// A node behaves like chalkd in these respects:
//   - It runs an image, given by its root hash, and can have another one staged and activated.
//   - It has a config, config trials and a fence.
//   - It answers each hook from its Script, or with OK.
//   - It returns the recorded result of a write hook to another call of the same run and step.
//
// A reboot takes the node down for a boot time. A request takes some latency to arrive. Both are
// zero by default, and otherwise drawn from Cluster.Seed. Fields of Node inject faults: a node that
// is down, calls that do not reach it or lose their answers, slow pulls, and boots that are
// unhealthy, fall back or hang.
//
// Every request that arrives and every change is an Event with the bubble's virtual time. History
// returns them in order, and OnEvent receives each one as it happens.
//
// An executor is an engine that stands for one chalkctl process. Each executor reaches the cluster
// through its own View, and its requests and changes carry its name. View.Crash simulates that the
// process died: from then on its view reaches no node.
//
//	c := simnode.New("lab", orchestration, hooks,
//		&simnode.Node{Name: "db-1", Running: root1, Facts: map[string]any{"leader": true}},
//		&simnode.Node{Name: "db-2", Running: root1, Script: map[string][]string{"drain": {"RETRY 5s", "OK"}}})
//	e := &engine.Engine{Nodes: c, Dial: c.Dial, ...}
//	// run e inside synctest.Test, then read c.History()
//
// The package must not import the engine, because the engine's own tests use it.
package simnode

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simrand"
)

// Cluster is a simulated cluster of Nodes. It is a flavor.Nodes, for an engine's Nodes, and its
// Dial can be an engine's Dial. Create it with New.
type Cluster struct {
	Name string
	// Orchestration and Hooks are the bundle of every node's image, unless the node sets its own.
	// Contract returns them.
	Orchestration, Hooks []byte
	Nodes                map[string]*Node
	// OnCall, when set, is called for each hook that a node answered, before the caller gets the
	// answer. The cluster's lock is held.
	OnCall func(hook, node string)
	// OnEvent, when set, receives each event as it is added to the history. The cluster's lock is
	// held.
	OnEvent func(Event)
	// Answer, when set, is asked before the node's Script for each hook call that a node runs. If
	// ok is true, it returns the answer, in the format of Script. It is not asked for a write hook
	// that the node answers from its recorded result. The cluster's lock is held.
	Answer func(Call) (answer string, ok bool)
	// Operator makes the nodes treat the caller like a client with the operator role, which may not
	// read their config. Partial makes the cluster appear without its documents, as when there are
	// no cluster files.
	Operator, Partial bool
	// Images are the images that an upgrade can stage. A node that stages one returns the image's
	// bundle as its staged contract, and uses the image's hooks for staged calls.
	Images []Image
	// Seed determines the random latency of each request and the boot time of each reboot. simrand
	// draws them.
	Seed uint64
	// Latency is the range of the time that a request takes to reach its node. Zero means no
	// latency.
	Latency simrand.Range
	// Boot is the range of the time until a node is up again after a reboot. A node can set its own
	// Boot. Zero means that a reboot is over at once.
	Boot simrand.Range

	mu      sync.Mutex
	history []Event
	// self is the view for the cluster's own Call and Dial. It has no executor.
	self *View
	// table is the cluster's hook table. tables caches the parsed hook tables of all images, by
	// their hooks.json.
	table  *hook.Table
	tables map[string]*hook.Table
}

// Node is a simulated node. A test sets its fields before the run. During a run, hold the cluster's
// Lock to read or change them.
type Node struct {
	Name, Flavor string
	// Platform is the platform that Info reports, by default metal.
	Platform string
	// Architecture is the architecture that Info reports, or empty as from an older chalkd.
	Architecture string
	// Running is the root hash of the running image, and Staged that of the image in the inactive
	// slot. Active is set if the staged image boots next.
	Running, Staged []byte
	Active          bool
	// Config has the node's documents as YAML, and Version is their version. Desired has the
	// documents that the cluster wants for it, by default Config. Activation is the activation of
	// the config in its status.
	Config, Version, Desired string
	Activation               *nodev1.ConfigActivation
	// Facts are returned by hooks that have facts, such as the facts hook. HookFacts replace them
	// for individual hooks, such as a cluster health hook.
	Facts     map[string]any
	HookFacts map[string]map[string]any
	// Previous is the image that its status reports as the previous one. StagedOrchestration and
	// StagedHooks are the bundle of its staged image. The node only returns that bundle while an
	// image is staged.
	Previous                         []byte
	StagedOrchestration, StagedHooks []byte
	// Orchestration and Hooks, when set, replace the cluster's bundle for this node's running
	// image. A node of another flavor than the cluster's hooks does not use the cluster's bundle.
	Orchestration, Hooks []byte
	// FlavorFacts and StagedFlavorFacts are the flavor facts of the running and the staged image,
	// which the node's contract returns.
	FlavorFacts, StagedFlavorFacts []byte
	// Script lists the answers of each hook on this node, in order. The last one repeats. A hook
	// without a script answers OK. The answers are "OK", "OK message", "RETRY", "RETRY 2s", "DENIED
	// REASON message", "FAILED message", which fails the call with HOOK_FAILED, and "HANG", which
	// never answers.
	Script map[string][]string
	// Unhealthy makes its boots unhealthy. Down makes it unreachable.
	Unhealthy, Down bool
	// LoseAnswers is the number of next calls that the node takes but whose answers are lost, as
	// when a connection breaks. Unreached is the number of next calls that do not reach the node,
	// as with Down.
	LoseAnswers, Unreached int
	// Pull is how long an upgrade takes to pull its image, counted from the event "pull <node>".
	Pull time.Duration
	// DeactivateFails makes DeactivateImage fail.
	DeactivateFails bool
	// Fence is the fence that the node has already accepted when New serves it, or nil.
	Fence *nodev1.Fence
	// Boot, when set, replaces the cluster's Boot for this node.
	Boot simrand.Range
	// DownFrom lists executors that cannot reach the node, as after a network cut. Others still
	// can.
	DownFrom map[string]bool
	// Materials are the materials that its status reports and node.materials reads. A delivery of
	// materials replaces them. Nil means none.
	Materials *nodev1.MaterialsStatus
	// FallsBack makes a boot into an activated image come up on the previous image instead. The
	// activated image is then only staged again. BootHangs makes a boot never come up. Each applies
	// to every reboot while it is set.
	FallsBack, BootHangs bool

	c *Cluster
	// bootID is the ID of its boot, and reboots the number of its reboots. down is set from a
	// reboot until the node is up again. The node is not reachable in between.
	bootID, reboots int
	down            bool
	// booting is set from a reboot until its boot time is over.
	booting bool
	// requests counts its requests by method. The count is part of the key for a request's latency.
	requests map[string]int
	// deactivated is set after DeactivateImage, while the staged image waits under its staged name.
	deactivated bool
	fence       *nodev1.Fence
	trial       *nodev1.ConfigTrial
	// answered counts the answers of each hook, which determines the next one in the script.
	answered map[string]int
	// results are the final results of its write hooks, by run and step.
	results map[[2]string]*hookv1.RunResponse
	mux     http.Handler
}

// viewKey is the context key for the view that sent a request.
type viewKey struct{}

// viewOf returns the view that sent the request of ctx, or nil if there is none.
func viewOf(ctx context.Context) *View {
	v, _ := ctx.Value(viewKey{}).(*View)
	return v
}

// executorOf returns the executor that sent the request of ctx. It is empty for the cluster's own
// requests.
func executorOf(ctx context.Context) string {
	if v := viewOf(ctx); v != nil {
		return v.executor
	}
	return ""
}

// New returns the cluster name with the nodes, all served in this process. orchestration and hooks
// are the orchestration.json and hooks.json of the image that the nodes run, unless a node sets its
// own. Table makes a hooks.json. A node without a flavor gets the flavor of hooks. New panics if
// hooks does not parse.
func New(name string, orchestration, hooks []byte, nodes ...*Node) *Cluster {
	c := &Cluster{Name: name, Orchestration: orchestration, Hooks: hooks, Nodes: map[string]*Node{}, tables: map[string]*hook.Table{}}
	c.self = &View{c: c}
	if len(hooks) > 0 {
		t, err := c.parse(hooks)
		if err != nil {
			panic(err)
		}
		c.table = t
	}
	for _, n := range nodes {
		if n.Flavor == "" && c.table != nil {
			n.Flavor = c.table.Flavor
		}
		n.c, n.answered, n.results, n.requests = c, map[string]int{}, map[[2]string]*hookv1.RunResponse{}, map[string]int{}
		n.fence = n.Fence
		server := connect.NewServer()
		nodev1connect.RegisterNodeServiceHandler(server, nodeService{n: n})
		hookv1connect.RegisterHookServiceHandler(server, hookService{n})
		// As chalkd, the node does not compress its answers.
		mux := http.NewServeMux()
		connecthttp.Mount(mux, server, connecthttp.WithCompressors())
		n.mux = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			c.mu.Lock()
			if c.Latency != (simrand.Range{}) {
				// Key the latency by node, method and the number of such calls. It then does not
				// depend on the order of calls to other nodes or methods.
				n.requests[method]++
				d := c.Latency.Draw(c.Seed, fmt.Sprintf("call/%s/%s#%d", n.Name, method, n.requests[method]))
				c.mu.Unlock()
				time.Sleep(d)
				c.mu.Lock()
			}
			// The request arrives now, under the lock that also protects a crash. If its executor
			// crashed while the request was in transit, it never arrives.
			if v := viewOf(r.Context()); v != nil && v.crashed {
				c.mu.Unlock()
				// Read what the client still sends, so that the sends of a client stream end and
				// its close receives the error, as with a closed connection.
				_, _ = io.Copy(io.Discard, r.Body)
				_ = connecthttp.NewErrorWriter().Write(w, r, connect.NewError(connect.CodeUnavailable, "reach "+n.Name+": executor "+v.executor+" crashed"))
				return
			}
			c.record(Event{Kind: KindRequest, Node: n.Name, Executor: executorOf(r.Context()), Procedure: method})
			c.mu.Unlock()
			mux.ServeHTTP(w, r)
		})
		c.Nodes[n.Name] = n
	}
	return c
}

// Cluster returns the cluster that the nodes belong to. Its documents are the nodes' Desired, or
// else their Config.
func (c *Cluster) Cluster() flavor.Cluster { return cluster{c} }

// Call runs fn on a connection to node, through the cluster's own view. See View.Call.
func (c *Cluster) Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error {
	return c.self.Call(ctx, node, fn)
}

// Dial opens a new connection to node, through the cluster's own view. See View.Dial.
func (c *Cluster) Dial(ctx context.Context, node string) (*client.Conn, error) {
	return c.self.Dial(ctx, node)
}

// ViaFirst calls fn on the first of names that answers. See flavor.Nodes.
func (c *Cluster) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return c.self.ViaFirst(ctx, names, next, fn)
}

// View is the cluster as one executor sees it, like the chalkctl process of one operator. It is a
// flavor.Nodes for an engine's Nodes, and has a Dial for the engine's Dial. Its requests, and the
// changes and hook calls that they make, are recorded as events of its executor. After Crash, the
// view reaches no node any more, not even on connections that it already has.
type View struct {
	c        *Cluster
	executor string
	// crashed is set by Crash. The cluster's lock guards it.
	crashed bool
}

// View returns a new view for the executor with this name. It has not crashed, even if an earlier
// view of the executor did.
func (c *Cluster) View(executor string) *View { return &View{c: c, executor: executor} }

// Executor returns the name of the view's executor.
func (v *View) Executor() string { return v.executor }

// Cluster returns the cluster that the nodes belong to. See Cluster.Cluster.
func (v *View) Cluster() flavor.Cluster { return cluster{v.c} }

// Crash cuts off the view's executor, as if its process died. From now on, every request of the
// view fails unsent, and the history records the crash. A request that a node already took still
// runs there. One that is still in transit never arrives and fails. A second Crash does nothing.
//
// The caller must not hold the cluster's lock. In OnEvent, which runs with the lock, use
// CrashLocked.
func (v *View) Crash() {
	v.c.mu.Lock()
	defer v.c.mu.Unlock()
	v.CrashLocked()
}

// CrashLocked is Crash for a caller that holds the cluster's lock, such as OnEvent. The crash then
// happens at the instant of that event, before any other request.
func (v *View) CrashLocked() {
	if !v.crashed {
		v.crashed = true
		v.c.record(Event{Kind: KindCrash, Executor: v.executor})
	}
}

// Crashed reports whether the view's executor crashed.
func (v *View) Crashed() bool {
	v.c.mu.Lock()
	defer v.c.mu.Unlock()
	return v.crashed
}

// refused returns the reason why a request of the view does not reach n, or nil if it does. Either
// the view's executor crashed, or n is down, for all executors, for this one or for a reboot. The
// caller must hold the lock.
func (v *View) refused(n *Node) error {
	switch {
	case v.crashed:
		return connect.NewError(connect.CodeUnavailable, "reach "+n.Name+": executor "+v.executor+" crashed")
	case n.Down || n.down || n.DownFrom[v.executor]:
		return connect.NewError(connect.CodeUnavailable, "reach "+n.Name+": connection refused")
	}
	return nil
}

// conn returns a connection of the view to n. It checks before each request whether n can be
// reached.
func (v *View) conn(n *Node) *client.Conn {
	// Every request carries its view, even an unnamed one, so that a crash can drop it in transit.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), viewKey{}, v)))
	})
	return client.InProcessReaching(h, func() error {
		v.c.mu.Lock()
		defer v.c.mu.Unlock()
		return v.refused(n)
	})
}

// Call runs fn on a connection to node. The error of fn gets the node's name. If the node is down
// or rebooting, or the view crashed, a request fails unsent, like a refused connection. Unreached
// and LoseAnswers count uses of Call, not requests.
func (v *View) Call(ctx context.Context, node string, fn func(conn *client.Conn) error) error {
	n, ok := v.c.Nodes[node]
	if !ok {
		return flavor.Named(node, fmt.Errorf("no node %s", node))
	}
	v.c.mu.Lock()
	err := v.refused(n)
	if err == nil && n.Unreached > 0 {
		n.Unreached--
		err = connect.NewError(connect.CodeUnavailable, "reach "+node+": connection refused")
	}
	v.c.mu.Unlock()
	if err != nil {
		return flavor.Named(node, client.Unsent(err))
	}
	err = fn(v.conn(n))
	v.c.mu.Lock()
	lost := n.LoseAnswers > 0
	if lost {
		n.LoseAnswers--
	}
	v.c.mu.Unlock()
	if lost {
		err = connect.NewError(connect.CodeUnavailable, "read "+node+": connection reset by peer")
	}
	return flavor.Named(node, err)
}

// Dial opens a new connection to node, as an engine's Dial does. If the node is down or rebooting,
// or the view crashed, Dial fails. The same applies to later requests on the connection.
func (v *View) Dial(_ context.Context, node string) (*client.Conn, error) {
	n, ok := v.c.Nodes[node]
	if !ok {
		return nil, fmt.Errorf("no node %s", node)
	}
	v.c.mu.Lock()
	err := v.refused(n)
	v.c.mu.Unlock()
	if err != nil {
		return nil, client.Unsent(err)
	}
	return v.conn(n), nil
}

// ViaFirst calls fn on the first of names that answers. See flavor.Nodes.
func (v *View) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return flavor.ViaFirst(ctx, v.Call, names, next, fn)
}

// History returns all events so far, in order.
func (c *Cluster) History() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.history)
}

// Events returns the text of the events that changed nodes or ran hooks, in order, such as "reboot
// cp1" or "hook drain on cp1 for w1: OK" (see Event.String). It leaves out requests and replayed
// hooks.
func (c *Cluster) Events() []string {
	var out []string
	for _, e := range c.History() {
		if e.Kind != KindRequest && !e.Replayed {
			out = append(out, e.String())
		}
	}
	return out
}

// Calls returns the hook calls that the nodes received, such as "quorum on cp2 for cp1 (attempt 1):
// OK" or "drain on cp1 (replayed): OK".
func (c *Cluster) Calls() []string {
	var out []string
	for _, e := range c.History() {
		switch {
		case e.Kind != KindHook:
		case e.Replayed:
			out = append(out, fmt.Sprintf("%s on %s (replayed): %s", e.Hook, e.Node, e.Result))
		default:
			out = append(out, fmt.Sprintf("%s (attempt %d): %s", e.call(), e.Attempt, e.Result))
		}
	}
	return out
}

// Lock takes the cluster's lock and returns the function that releases it. A test needs it to
// change nodes during a run.
func (c *Cluster) Lock() func() {
	c.mu.Lock()
	return c.mu.Unlock
}

// record adds e to the history with the virtual time. The caller must hold the lock.
func (c *Cluster) record(e Event) {
	e.At = time.Now()
	c.history = append(c.history, e)
	if c.OnEvent != nil {
		c.OnEvent(e)
	}
}

// Call is a hook call that a node runs, as Cluster.Answer receives it. Target is the node that the
// call is for. Staged is set if the staged image's hook runs. Executor, Attempt and Args come from
// the caller.
type Call struct {
	Node, Hook, Target, Executor string
	Staged                       bool
	Attempt                      uint32
	Args                         map[string]any
}

// Rebooting reports whether the node is down for a reboot. If its boot hangs, that stays true. The
// caller must hold the cluster's lock.
func (n *Node) Rebooting() bool { return n.down }

// Trial reports whether a config trial is open on the node. The caller must hold the cluster's
// lock.
func (n *Node) Trial() bool { return n.trial != nil }

// answer returns the answer of Cluster.Answer to call, if any. The caller must hold the lock.
func (c *Cluster) answer(call Call) (string, bool) {
	if c.Answer == nil {
		return "", false
	}
	return c.Answer(call)
}

// Record adds e to the history at the current virtual time, and OnEvent receives it. A simulator
// uses it for events that do not come from nodes, such as changes of a run or injected faults. The
// caller must not hold the cluster's lock. In OnEvent, which runs with the lock, use RecordLocked.
func (c *Cluster) Record(e Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.record(e)
}

// RecordLocked is Record for a caller that holds the cluster's lock, such as OnEvent.
func (c *Cluster) RecordLocked(e Event) { c.record(e) }

// Booting reports whether the boot time of any node is still running. A boot that hangs no longer
// counts once its boot time is over.
func (c *Cluster) Booting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.Nodes {
		if n.booting {
			return true
		}
	}
	return false
}

// event records a change on node n. executor is the one whose request made it, or empty if the node
// did it by itself. The caller must hold the lock.
func (n *Node) event(executor string, kind Kind, detail string) {
	e := Event{Kind: kind, Node: n.Name, Executor: executor, Detail: detail}
	if executor != "" && kind != KindPull && n.fence != nil {
		// The change is a side effect that the node accepted under its fence.
		e.Fence = n.fence.Generation
	}
	n.c.record(e)
}

// parse returns the hook table of hooks, and parses it only once. The caller must hold the lock,
// unless the cluster is new.
func (c *Cluster) parse(hooks []byte) (*hook.Table, error) {
	if t, ok := c.tables[string(hooks)]; ok {
		return t, nil
	}
	t, err := hook.ParseTable(hooks)
	if err != nil {
		return nil, err
	}
	c.tables[string(hooks)] = t
	return t, nil
}

type cluster struct{ c *Cluster }

func (c cluster) Name() string        { return c.c.Name }
func (c cluster) Partial() bool       { return c.c.Partial }
func (c cluster) NodeNames() []string { return slices.Sorted(maps.Keys(c.c.Nodes)) }
func (c cluster) Documents(node string) ([]config.Document, error) {
	n, ok := c.c.Nodes[node]
	if !ok {
		return nil, fmt.Errorf("no node %s", node)
	}
	c.c.mu.Lock()
	text := n.Desired
	if text == "" {
		text = n.Config
	}
	c.c.mu.Unlock()
	return config.Parse(strings.NewReader(text))
}

// Image is an engine.Image for an upgrade. The nodes pull it from a registry instead of receiving
// it as a stream. Add it to Cluster.Images, so that a node that stages it returns its bundle.
type Image struct {
	// ImageName is the image's name, and Root its root hash.
	ImageName string
	Root      []byte
	// Architecture is the architecture in its header, or empty if a test does not need it.
	Architecture string
	// Orchestration and Hooks are its orchestration.json and hooks.json.
	Orchestration, Hooks []byte
	// FlavorFacts are the image's flavor facts.
	FlavorFacts []byte
}

// Name returns the image's name.
func (i Image) Name() string { return i.ImageName }

// Header identifies the image by its root hash.
func (i Image) Header() *nodev1.ImageHeader {
	return &nodev1.ImageHeader{RootHash: i.Root, Architecture: i.Architecture}
}

// Source returns the image's reference in registry.test, the registry that the nodes pull from.
func (i Image) Source() *nodev1.ImageSource {
	return &nodev1.ImageSource{Source: &nodev1.ImageSource_Oci{Oci: &nodev1.RegistryImage{Reference: i.Origin()}}}
}

// Size returns 0, because the image is pulled and not streamed.
func (Image) Size() uint64 { return 0 }

// Stream always fails, because the image is pulled and not streamed.
func (Image) Stream() (io.Reader, func(), error) { return nil, nil, errors.New("pulled") }

// Facts returns the image's FlavorFacts.
func (i Image) Facts() []byte { return i.FlavorFacts }

// Origin returns the image's reference in registry.test.
func (i Image) Origin() string { return "registry.test/" + i.ImageName }

// Bundle returns the image's orchestration bundle.
func (i Image) Bundle() (*orchestration.Bundle, error) {
	return orchestration.Load(i.Orchestration, i.Hooks)
}

// nodeService is the NodeService of a node. It only implements the calls that the engine makes.
type nodeService struct {
	nodev1connect.UnimplementedNodeServiceHandler
	n *Node
}

func (s nodeService) lock() (*Node, func()) { return s.n, s.n.c.Lock() }

func (s nodeService) Info(context.Context, *nodev1.InfoRequest) (*nodev1.InfoResponse, error) {
	return &nodev1.InfoResponse{NodeName: s.n.Name, Flavor: s.n.Flavor, Platform: cmp.Or(s.n.Platform, "metal"), Architecture: s.n.Architecture}, nil
}

// Status returns the node's status. As in chalkd, a trial past its deadline is rolled back, which
// happens here before the answer.
func (s nodeService) Status(_ context.Context, req *nodev1.StatusRequest) (*nodev1.StatusResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	n.expire()
	b := &nodev1.BootStatus{Running: &nodev1.BootImage{RootHash: n.Running}, BootId: fmt.Sprint(n.bootID), Blessed: true}
	if n.Previous != nil {
		b.Previous = &nodev1.BootImage{RootHash: n.Previous}
	}
	if req.GetCheckHealth() {
		b.Health = &nodev1.BootHealth{Healthy: !n.Unhealthy, Settled: true}
		if n.Unhealthy {
			b.Health.Error = "it is scripted unhealthy"
		}
	}
	if n.Staged != nil {
		b.Staged, b.StagedState = &nodev1.BootImage{RootHash: n.Staged}, nodev1.SlotState_SLOT_STATE_STAGED
		if n.Active {
			b.StagedState = nodev1.SlotState_SLOT_STATE_ACTIVE
		}
	}
	return &nodev1.StatusResponse{Boot: b, ConfigVersion: n.Version, ConfigActivation: n.Activation, Trial: n.trial, Fence: n.fence, Materials: n.Materials}, nil
}

func (s nodeService) Contract(_ context.Context, req *nodev1.ContractRequest) (*nodev1.ContractResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if req.GetStaged() {
		if n.Staged == nil {
			return nil, connect.NewError(connect.CodeNotFound, "no image is staged in the inactive slot")
		}
		return &nodev1.ContractResponse{Orchestration: n.StagedOrchestration, Hooks: n.StagedHooks, DescriptorDigest: orchestration.Digest(n.StagedOrchestration, n.StagedHooks), FlavorFacts: n.StagedFlavorFacts}, nil
	}
	orch, hooks := n.running()
	return &nodev1.ContractResponse{Orchestration: orch, Hooks: hooks, DescriptorDigest: orchestration.Digest(orch, hooks), FlavorFacts: n.FlavorFacts}, nil
}

// expire rolls back a trial past its deadline, which chalkd does at the deadline. The caller must
// hold the lock.
func (n *Node) expire() {
	if n.trial != nil && !time.Now().Before(n.trial.Deadline.AsTime()) {
		n.Version, n.trial = n.trial.PreviousVersion, nil
		n.event("", KindRollbackConfig, "at the trial's deadline")
	}
}

// running returns the bundle of the image that the node runs: its own, or else the cluster's. An
// image of another flavor does not use the cluster's. The caller must hold the lock.
func (n *Node) running() (orch, hooks []byte) {
	if n.Orchestration != nil || n.Hooks != nil {
		return n.Orchestration, n.Hooks
	}
	if n.c.table != nil && n.Flavor == n.c.table.Flavor {
		return n.c.Orchestration, n.c.Hooks
	}
	return nil, nil
}

func (s nodeService) GetConfig(context.Context, *nodev1.GetConfigRequest) (*nodev1.GetConfigResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if n.c.Operator {
		return nil, connect.NewError(connect.CodePermissionDenied, "GetConfig needs the admin role")
	}
	if n.Config == "" {
		return nil, connect.NewError(connect.CodeNotFound, "no config")
	}
	return &nodev1.GetConfigResponse{Documents: n.Config, Version: n.Version}, nil
}

// fenced checks the token of a call as chalkd does. It refuses an older token, or an equal one from
// another executor, with STALE_FENCE. A newer token raises the node's fence. The caller must hold
// the lock.
func (n *Node) fenced(ctx context.Context) error {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInvalidArgument, "no call info")
	}
	header := info.RequestHeader().Get(client.FenceHeader)
	if header == "" && n.fence != nil {
		// As chalkd, refuse a change without a token once the node has accepted one.
		accepted := client.Fence{Cluster: n.fence.Cluster, Generation: n.fence.Generation}.String()
		detail, _ := client.NewReasonDetail(reason.FenceRequired, map[string]string{"accepted": accepted})
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("the node accepted fence %s; a change needs a fence of %s or newer", accepted, accepted)).WithDetail(detail)
	}
	f, err := client.ParseFence(header)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	f.Executor = info.RequestHeader().Get(client.ExecutorHeader)
	if n.fence != nil && (f.Generation < n.fence.Generation || f.Generation == n.fence.Generation && f.Executor != n.fence.Executor) {
		accepted := client.Fence{Cluster: n.fence.Cluster, Generation: n.fence.Generation}.String()
		detail, _ := client.NewReasonDetail(reason.StaleFence, map[string]string{"fence": f.String(), "accepted": accepted})
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("fence %s is older than %s", f, accepted)).WithDetail(detail)
	}
	if n.fence == nil || f.Generation > n.fence.Generation {
		n.fence = &nodev1.Fence{Cluster: f.Cluster, Generation: f.Generation, Executor: f.Executor}
	}
	return nil
}

func (s nodeService) Fence(ctx context.Context, _ *nodev1.FenceRequest) (*nodev1.FenceResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	return &nodev1.FenceResponse{Fence: n.fence}, nil
}

func (s nodeService) Upgrade(ctx context.Context, stream nodev1connect.NodeServiceUpgradeServerStream) (*nodev1.UpgradeResponse, error) {
	var root []byte
	for {
		req, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if h := req.GetHeader(); h != nil {
			root = h.GetImage().GetRootHash()
		}
	}
	n, unlock := s.lock()
	pull := n.Pull
	if pull > 0 {
		n.event(executorOf(ctx), KindPull, "")
	}
	unlock()
	time.Sleep(pull)
	n, unlock = s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	if bytes.Equal(root, n.Running) {
		return &nodev1.UpgradeResponse{AlreadyInstalled: true}, nil
	}
	n.Staged, n.Active = root, false
	for _, img := range n.c.Images {
		if bytes.Equal(img.Root, root) {
			n.StagedOrchestration, n.StagedHooks, n.StagedFlavorFacts = img.Orchestration, img.Hooks, img.FlavorFacts
		}
	}
	n.event(executorOf(ctx), KindStage, "")
	return &nodev1.UpgradeResponse{Entry: "chalkos_2.efi"}, nil
}

func (s nodeService) ActivateImage(ctx context.Context, req *nodev1.ActivateImageRequest) (*nodev1.ActivateImageResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	switch {
	case bytes.Equal(req.GetRootHash(), n.Running):
		return &nodev1.ActivateImageResponse{AlreadyInstalled: true}, nil
	case !bytes.Equal(req.GetRootHash(), n.Staged):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("the image %x is not staged", req.GetRootHash()))
	}
	n.Active, n.deactivated = true, false
	n.event(executorOf(ctx), KindActivate, "")
	return &nodev1.ActivateImageResponse{Entry: "chalkos_2+3.efi"}, nil
}

// DeactivateImage makes the running image boot next again. The other image stays staged.
func (s nodeService) DeactivateImage(ctx context.Context, req *nodev1.DeactivateImageRequest) (*nodev1.DeactivateImageResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	switch {
	case n.DeactivateFails:
		return nil, connect.NewError(connect.CodeInternal, "rename the UKI: input/output error")
	case n.Staged == nil || !bytes.Equal(req.GetRootHash(), n.Staged):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("the image %x is not staged", req.GetRootHash()))
	case !n.Active:
		return &nodev1.DeactivateImageResponse{AlreadyInactive: true}, nil
	}
	n.Active, n.deactivated = false, true
	n.event(executorOf(ctx), KindDeactivate, "")
	return &nodev1.DeactivateImageResponse{}, nil
}

func (s nodeService) RollbackImage(ctx context.Context, req *nodev1.RollbackImageRequest) (*nodev1.RollbackImageResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	// As chalkd, refuse a rollback while a deactivated image waits under its staged name.
	if n.deactivated {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("the image %x is staged in the inactive slot", n.Staged))
	}
	n.Staged, n.Active = req.RootHash, true
	return &nodev1.RollbackImageResponse{Entry: "chalkos_1+3.efi"}, nil
}

// Reboot takes the node down until its boot time is over, or not at all if that is zero. It then
// boots the image that is due next, with a new boot ID. The boot is blessed, and healthy unless
// Unhealthy is set.
func (s nodeService) Reboot(ctx context.Context, _ *nodev1.RebootRequest) (*nodev1.RebootResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	n.reboot(executorOf(ctx), "")
	return &nodev1.RebootResponse{}, nil
}

// Interrupt reboots the node in place, as its infrastructure would, without a request or a fence.
// The history records the reboot as "interrupted". Otherwise it works like Reboot.
func (c *Cluster) Interrupt(node string) error {
	unlock := c.Lock()
	defer unlock()
	n := c.Nodes[node]
	if n == nil {
		return fmt.Errorf("no node %s", node)
	}
	n.reboot("", "interrupted")
	return nil
}

// reboot takes the node down, records the reboot with executor and detail, and boots the node after
// its boot time, or at once if that is zero. The caller must hold the lock.
func (n *Node) reboot(executor, detail string) {
	n.reboots++
	n.down = true
	n.event(executor, KindReboot, detail)
	boot := n.c.Boot
	if n.Boot != (simrand.Range{}) {
		boot = n.Boot
	}
	d := boot.Draw(n.c.Seed, fmt.Sprintf("reboot/%s#%d/boot", n.Name, n.reboots))
	if d == 0 {
		n.up()
		return
	}
	n.booting = true
	go func() {
		time.Sleep(d)
		unlock := n.c.Lock()
		defer unlock()
		n.booting = false
		n.up()
	}()
}

// up ends a reboot. The node boots its staged image if that is activated, and otherwise the one it
// ran. It can also fall back or hang. The caller must hold the lock.
func (n *Node) up() {
	if n.BootHangs {
		n.event("", KindHang, "")
		return
	}
	n.down = false
	n.bootID++
	switch {
	case n.Active && n.FallsBack:
		n.Active = false
		n.event("", KindFallback, "")
		return
	case n.Active:
		// Swap the images with their bundles. The new image uses its own bundle, or the cluster's
		// if it has none. The previous image keeps its bundle in the inactive slot.
		orch, hooks := n.running()
		n.Running, n.Staged, n.Active = n.Staged, n.Running, false
		n.Orchestration, n.Hooks, n.StagedOrchestration, n.StagedHooks = n.StagedOrchestration, n.StagedHooks, orch, hooks
		n.FlavorFacts, n.StagedFlavorFacts = n.StagedFlavorFacts, n.FlavorFacts
	}
	n.event("", KindBoot, "")
}

// ApplyConfig stores the request's config as the node's version, because a test's front end sends
// only a version. The node's documents do not change. It records a trial. Delivered materials
// replace those in the node's status.
func (s nodeService) ApplyConfig(ctx context.Context, req *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	if req.GetMaterials() != nil {
		index, err := materials.IndexOf(req.GetMaterials())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		n.Materials = index.Status()
	}
	switch {
	case req.GetTry() != nil:
		n.trial = &nodev1.ConfigTrial{Version: req.Config, PreviousVersion: n.Version, Deadline: timestamppb.New(time.Now().Add(req.GetTry().AsDuration()))}
		n.event(executorOf(ctx), KindApply, "on trial")
	case req.Config == "" && len(req.NodeCertificate) > 0:
		// A request with only a node certificate, as from a renewal, does not change the node's
		// config.
		n.event(executorOf(ctx), KindApply, "node certificate")
		return &nodev1.ApplyConfigResponse{}, nil
	default:
		n.event(executorOf(ctx), KindApply, "")
	}
	n.Version, n.Activation = req.Config, nil
	return &nodev1.ApplyConfigResponse{}, nil
}

func (s nodeService) ConfirmConfig(ctx context.Context, req *nodev1.ConfirmConfigRequest) (*nodev1.ConfirmConfigResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	n.expire()
	if n.trial == nil || req.GetVersion() != n.trial.Version {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("no trial of config %q is open", req.GetVersion()))
	}
	n.trial = nil
	n.event(executorOf(ctx), KindConfirm, "")
	return &nodev1.ConfirmConfigResponse{}, nil
}

func (s nodeService) RollbackConfig(ctx context.Context, req *nodev1.RollbackConfigRequest) (*nodev1.RollbackConfigResponse, error) {
	n, unlock := s.lock()
	defer unlock()
	if err := n.fenced(ctx); err != nil {
		return nil, err
	}
	if n.trial == nil || req.GetVersion() != n.trial.PreviousVersion {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("no trial rolls back to config %q", req.GetVersion()))
	}
	n.Version, n.trial = n.trial.PreviousVersion, nil
	n.event(executorOf(ctx), KindRollbackConfig, "")
	return &nodev1.RollbackConfigResponse{}, nil
}
