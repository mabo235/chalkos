package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// These are the acmedb flavor's hooks, as in the spec's examples.
type (
	acmeFacts struct {
		Member bool `json:"member"`
		Leader bool `json:"leader"`
	}
	excludingArgs struct {
		Excluding string `json:"excluding"`
	}
	awayArgs struct {
		Away string `json:"away"`
	}
	nodeArgs struct {
		Node string `json:"node"`
	}
	healthFacts struct {
		Healthy bool     `json:"healthy"`
		Down    []string `json:"down"`
	}
	none = hook.None
)

func readHook[A, F any](name string, opts ...hook.Option) hook.Handler {
	return hook.Read(name, func(context.Context, hook.Call, A) hook.Result[F] {
		var f F
		return hook.OK(f, "")
	}, opts...)
}

func writeHook[A any](name string, opts ...hook.Option) hook.Handler {
	return hook.Write(name, func(context.Context, hook.Call, A) hook.Result[none] { return hook.OK(none{}, "") }, opts...)
}

// acmeHooks returns acmedb's hook table.
func acmeHooks(t *testing.T) []byte {
	return simnode.Table(t, "acmedb",
		readHook[none, acmeFacts]("facts"),
		readHook[none, healthFacts]("health", hook.Reasons("LAGGING")),
		readHook[excludingArgs, none]("quorum", hook.Reasons("LAGGING")),
		readHook[none, none]("gate", hook.Reasons("LAGGING")),
		readHook[none, none]("caught-up", hook.Reasons("LAGGING")),
		writeHook[awayArgs]("leader-transfer", hook.Reasons("NOT_NOW")),
		writeHook[nodeArgs]("member-remove", hook.Reasons("NOT_A_MEMBER")),
		writeHook[none]("drain"),
		writeHook[none]("uncordon"),
	)
}

// acmeDescriptor returns a descriptor of the acmedb flavor with the given JSON fields. It has the
// flavor's facts hook, the roles voter and leader, and the role member for every node.
func acmeDescriptor(t *testing.T, fields string) []byte {
	t.Helper()
	d := `{"apiVersion": "orchestration.chalkos.dev/v1alpha1", "flavor": "acmedb", "facts": {"hook": "facts"},
		"roles": {"voter": "node.status.acmedb.member", "leader": "node.status.acmedb.leader", "member": "true"}`
	if fields != "" {
		d += ", " + fields
	}
	d += "}"
	var v any
	if err := json.Unmarshal([]byte(d), &v); err != nil {
		t.Fatalf("descriptor: %v\n%s", err, d)
	}
	b, err := orchestration.Load([]byte(d), acmeHooks(t))
	if err != nil {
		t.Fatal(err)
	}
	if problems := orchestration.Check(b, nil); len(problems) > 0 {
		t.Fatalf("the descriptor does not check: %q", problems)
	}
	return []byte(d)
}

// acmeNodes returns n acmedb nodes, db-1 onwards. They run the root hash 1… and are voters. The
// leader is db-2 unless leader names another node.
func acmeNodes(n int, leader string) []*simnode.Node {
	if leader == "" {
		leader = "db-2"
	}
	var nodes []*simnode.Node
	for i := range n {
		name := "db-" + string(rune('1'+i))
		nodes = append(nodes, &simnode.Node{
			Name: name, Running: root(1), Version: "v1",
			Facts: map[string]any{"member": true, "leader": name == leader},
		})
	}
	return nodes
}

// acmeLab returns a cluster of the nodes, whose images carry the descriptor, and an engine for it.
func acmeLab(t *testing.T, descriptor []byte, nodes ...*simnode.Node) (*simnode.Cluster, *Engine, *lines) {
	t.Helper()
	c := simnode.New("lab", descriptor, acmeHooks(t), nodes...)
	var out lines
	e := &Engine{
		Nodes: c, Executor: "test", Say: out.say, Warn: out.say, Dial: c.Dial, FrontEnd: testFrontEnd{},
		Poll: time.Second, Grace: time.Minute, GateWait: time.Minute, TrialEnd: time.Minute,
	}
	return c, e, &out
}

// acmeImage returns an image with the root hash 2… and the descriptor in its bundle.
func acmeImage(t *testing.T, descriptor []byte) simnode.Image {
	return simnode.Image{ImageName: "acme-2", Root: root(2), Orchestration: descriptor, Hooks: acmeHooks(t)}
}

// acmeUpgrade returns a request that upgrades the named nodes, or every node if none is named, to
// the image.
func acmeUpgrade(c *simnode.Cluster, img Image, names ...string) Request {
	all := c.Cluster().NodeNames()
	if len(names) == 0 {
		names = all
	}
	images := map[string]Image{}
	for _, name := range names {
		images[name] = img
	}
	return Request{Kind: KindUpgrade, Nodes: names, All: all, Images: images}
}

// runAll plans, starts and runs the request. The record is nil if the plan refused the request.
func runAll(t *testing.T, e *Engine, req Request) (*Record, error) {
	t.Helper()
	return runIn(t.Context(), e, req)
}

// runIn is runAll with a context.
func runIn(ctx context.Context, e *Engine, req Request) (*Record, error) {
	rec, err := e.Plan(ctx, req)
	if err != nil {
		return nil, err
	}
	ctx, _, err = e.Start(ctx, rec)
	if err != nil {
		return rec, err
	}
	err = e.Run(ctx)
	return e.Record(), err
}

// resumeIn plans req, resumes the run in req.Resume and runs it in ctx.
func resumeIn(ctx context.Context, e *Engine, req Request) (*Record, error) {
	planned, err := e.Plan(ctx, req)
	if err != nil {
		return nil, err
	}
	ctx, _, err = e.Resume(ctx, planned)
	if err == nil {
		err = e.Run(ctx)
	}
	return e.Record(), err
}

// callsOf lists the calls of the hook in the cluster, for example "quorum on db-2 for db-1 …".
func callsOf(c *simnode.Cluster, hookName string) []string {
	var out []string
	for _, call := range c.Calls() {
		if strings.HasPrefix(call, hookName+" on ") {
			out = append(out, call)
		}
	}
	return out
}

// reboots lists the rebooted nodes in order.
func reboots(c *simnode.Cluster) []string {
	var out []string
	for _, ev := range c.Events() {
		if name, ok := strings.CutPrefix(ev, "reboot "); ok {
			out = append(out, name)
		}
	}
	return out
}

// TestCrashedExecutorChangesNothing cuts off the executor's view once db-1 has staged its image.
// After that crash the engine changes no node, although its context is still alive. db-1 is not
// activated, the other nodes are not staged, and the run fails.
func TestCrashedExecutorChangesNothing(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		c, e, out := acmeLab(t, d, acmeNodes(3, "")...)
		alice := c.View("alice")
		e.Nodes, e.Dial = alice, alice.Dial
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindStage && ev.Node == "db-1" {
				alice.CrashLocked()
			}
		}
		if _, err := runAll(t, e, acmeUpgrade(c, acmeImage(t, d))); err == nil {
			t.Fatalf("the run of a crashed executor succeeded\n%s", out)
		}
		crashed := false
		for _, ev := range c.History() {
			switch {
			case ev.Kind == simnode.KindCrash:
				crashed = true
			case crashed && ev.Executor == "alice":
				t.Errorf("alice's %q after her crash", ev)
			}
		}
		if !crashed {
			t.Error("no crash in the history")
		}
		for _, name := range []string{"db-2", "db-3"} {
			if c.Nodes[name].Staged != nil {
				t.Errorf("%s staged an image after alice crashed", name)
			}
		}
		if c.Nodes["db-1"].Active {
			t.Error("db-1 was activated after alice crashed")
		}
	})
}
