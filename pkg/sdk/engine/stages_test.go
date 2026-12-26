package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// These are the plan hook's arguments and facts, as a flavor's hook program declares them.
type (
	planArgs struct {
		Nodes map[string]any `json:"nodes"`
		Flags map[string]any `json:"flags"`
	}
	planFacts struct {
		Stages []any `json:"stages"`
	}
)

// stagesHooks returns acmedb's hook table with its plan hook.
func stagesHooks(t *testing.T) []byte {
	return simnode.Table(t, "acmedb",
		readHook[none, acmeFacts]("facts"),
		readHook[planArgs, planFacts]("plan", hook.Reasons("DOWNGRADE_UNSUPPORTED")),
		writeHook[none]("uncordon"),
	)
}

// stagesDescriptor returns stagesDescriptorWith without other fields than the holdNote.
func stagesDescriptor(t *testing.T, holdNote string) []byte {
	t.Helper()
	return stagesDescriptorWith(t, `"holdNote": "`+holdNote+`"`)
}

// stagesDescriptorWith returns acmedb's descriptor with a plan hook and the given fields. Its
// coordinators are the nodes called cp…, which go first, one at a time. It uncordons a node once
// it has booted.
func stagesDescriptorWith(t *testing.T, fields string) []byte {
	t.Helper()
	d := `{"apiVersion": "orchestration.chalkos.dev/v1alpha1", "flavor": "acmedb", "facts": {"hook": "facts"},
		"plan": {"hook": "plan"}, ` + fields + `,
		"roles": {"coordinator": "node.name.startsWith('cp')", "member": "true"},
		"order": [{"select": "role.coordinator", "maxParallel": 1}],
		"phases": {"afterReboot": {"actions": [{"hook": "uncordon", "on": "target"}]}}}`
	b, err := orchestration.Load([]byte(d), stagesHooks(t))
	if err != nil {
		t.Fatal(err)
	}
	if problems := orchestration.Check(b, nil); len(problems) > 0 {
		t.Fatalf("the descriptor does not check: %q", problems)
	}
	return []byte(d)
}

// stagesNode returns a node that runs the image with this root hash and descriptor.
func stagesNode(t *testing.T, name string, r byte, descriptor []byte) *simnode.Node {
	return &simnode.Node{
		Name: name, Running: root(r), Version: "v1", Orchestration: descriptor, Hooks: stagesHooks(t),
		Facts: map[string]any{"member": true, "leader": name == "cp1"},
	}
}

// stagesLab returns a cluster of the nodes and an upgrade of every node to the image t, which has
// the root hash 9 and the descriptor. The nodes' plan hooks answer the stages, given as JSON.
func stagesLab(t *testing.T, descriptor []byte, stages string, nodes ...*simnode.Node) (*simnode.Cluster, *Engine, *lines, Request) {
	t.Helper()
	img := simnode.Image{ImageName: "t", Root: root(9), Orchestration: descriptor, Hooks: stagesHooks(t)}
	for _, n := range nodes {
		setPlan(t, n, stages)
	}
	c, e, out := acmeLab(t, descriptor, nodes...)
	c.Images = []simnode.Image{img}
	return c, e, out, acmeUpgrade(c, img)
}

// setPlan makes the node's plan hook answer the stages, given as JSON.
func setPlan(t *testing.T, n *simnode.Node, stages string) {
	t.Helper()
	var facts map[string]any
	if err := json.Unmarshal([]byte(`{"stages": [`+stages+`]}`), &facts); err != nil {
		t.Fatalf("stages: %v", err)
	}
	n.HookFacts = map[string]map[string]any{"plan": facts}
}

const (
	coordinatorsStage = `{"name": "coordinators", "select": "role.coordinator", "image": "desired", "config": "desired",
		"versions": {"members": true}, "requires": "cluster.nodes.all(n, n.status.acmedb.member == stage.versions.members)"}`
	workersStage = `{"name": "workers", "select": "!role.coordinator", "image": "desired"}`
)

// TestStagesOfAClusterMidUpgrade proves that a cluster in the middle of an upgrade plans with the
// descriptor of its target image. Two nodes run image a, two run image b, and cp3 already runs the
// target t.
//
// The plan hook of t runs once, from the running image of cp3, the first coordinator that runs t.
// It gets every node's running and desired config and image facts, and the answer of its facts
// hook. The older images give that answer under the hook's name.
//
// The two stages take the coordinators, one at a time, and then the workers. cp3 already runs t and
// is not rebooted.
func TestStagesOfAClusterMidUpgrade(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		a, b, target := stagesDescriptor(t, "a"), stagesDescriptor(t, "b"), stagesDescriptor(t, "t")
		nodes := []*simnode.Node{
			stagesNode(t, "cp1", 1, a), stagesNode(t, "w1", 1, a),
			stagesNode(t, "cp2", 2, b), stagesNode(t, "w2", 2, b),
			stagesNode(t, "cp3", 9, target),
		}
		c, e, out, req := stagesLab(t, target, coordinatorsStage+", "+workersStage, nodes...)
		rec, err := runAll(t, e, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if p := e.descriptors()["acmedb"]; p.c.Bundle.Digest != orchestration.Digest(target, stagesHooks(t)) {
			t.Errorf("the run follows %s", p.c.Bundle.Digest)
		}
		plans := callsOf(c, "plan")
		if len(plans) != 1 || !strings.HasPrefix(plans[0], "plan on cp3 with ") || !strings.HasSuffix(plans[0], "(attempt 1): OK") {
			t.Fatalf("plan calls %q", plans)
		}
		var args planArgs
		if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(plans[0], "plan on cp3 with "), " (attempt 1): OK")), &args); err != nil {
			t.Fatal(err)
		}
		if len(args.Nodes) != 5 || args.Flags == nil || len(args.Flags) != 0 {
			t.Errorf("the plan is given %d nodes and the flags %v, want 5 and none", len(args.Nodes), args.Flags)
		}
		w1, _ := json.Marshal(args.Nodes["w1"])
		if !strings.Contains(string(w1), `"status":{"leader":false,"member":true}`) || !strings.Contains(string(w1), `"running":{"config":{"documents":[],"version":"v1"},"image":{}}`) {
			t.Errorf("w1's arguments %s", w1)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1", "cp2", "w1", "w2"}) {
			t.Errorf("reboots %q", got)
		}
		if rec.Plans != 1 || len(rec.Plan) != 2 || rec.Plan[0].Stage != "coordinators" || rec.Plan[1].Stage != "workers" {
			t.Fatalf("plan %+v, plans %d", rec.Plan, rec.Plans)
		}
		for _, st := range rec.Plan {
			if st.State != Succeeded || st.Skipped != "" {
				t.Errorf("stage %s: %s %s", st.Stage, st.State, st.Skipped)
			}
		}
		if got := rec.Plan[0].Waves; !slices.EqualFunc(got, [][]string{{"cp1"}, {"cp2"}, {"cp3"}}, slices.Equal) {
			t.Errorf("coordinators' waves %q", got)
		}
		for _, line := range []string{
			"plan: acmedb/plan on cp3 (running image), descriptor " + shortDigest(orchestration.Digest(target, stagesHooks(t))),
			"stage 1  coordinators  reboot  cp1 → cp2 → cp3",
			"stage 2  workers  reboot  w1 → w2",
		} {
			if !out.has(line) {
				t.Errorf("no line %q in\n%s", line, out)
			}
		}
	})
}

// TestPlanFromTheStagedImage covers a cluster without a coordinator that runs the target image. The
// engine stages the image on the first coordinator of the run and plans there from the staged
// image.
func TestPlanFromTheStagedImage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d, old := stagesDescriptor(t, "t"), stagesDescriptor(t, "a")
		c, e, out, req := stagesLab(t, d, coordinatorsStage+", "+workersStage,
			stagesNode(t, "cp1", 1, old), stagesNode(t, "cp2", 1, old), stagesNode(t, "w1", 1, old))
		if _, err := runAll(t, e, req); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if plans := callsOf(c, "plan"); len(plans) != 1 || !strings.HasPrefix(plans[0], "plan on cp1 (staged) with ") {
			t.Errorf("plan calls %q", plans)
		}
		events := c.Events()
		if i := slices.IndexFunc(events, func(ev string) bool { return strings.HasPrefix(ev, "hook plan ") }); i < 1 || events[i-1] != "stage cp1" {
			t.Errorf("events %q: cp1 stages its image before the plan", events)
		}
		if !out.has("plan: acmedb/plan on cp1 (image staged), descriptor " + shortDigest(orchestration.Digest(d, stagesHooks(t)))) {
			t.Errorf("lines\n%s", out)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1", "cp2", "w1"}) {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestStageRequiresFails proves that a stage whose requires does not hold when it starts fails the
// run before its first node.
func TestStageRequiresFails(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := coordinatorsStage + `, {"name": "workers", "select": "!role.coordinator", "image": "desired",
			"requires": "cluster.nodes.all(n, !n.status.acmedb.leader)"}`
		c, e, out, req := stagesLab(t, d, stages, stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		rec, err := runAll(t, e, req)
		if err == nil || err.Error() != "stage workers requires cluster.nodes.all(n, !n.status.acmedb.leader), which does not hold" {
			t.Fatalf("err = %v\n%s", err, out)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1"}) {
			t.Errorf("reboots %q", got)
		}
		if rec.State != Failed || rec.Plan[0].State != Succeeded || rec.Plan[1].State != Failed {
			t.Errorf("record %s, stages %s %s", rec.State, rec.Plan[0].State, rec.Plan[1].State)
		}
	})
}

// TestStagesSkipped proves that a stage whose done holds before it starts is skipped, and that its
// nodes go through the rest stage. A stage whose nodes already run what it gives is not skipped,
// but does not change them.
func TestStagesSkipped(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := `{"name": "coordinators", "select": "role.coordinator", "image": "desired", "done": "true"},
			{"name": "workers", "select": "!role.coordinator", "image": "desired"}`
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 9, d)}
		c, e, out, req := stagesLab(t, d, stages, nodes...)
		rec, err := runAll(t, e, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var got []string
		for _, st := range rec.Plan {
			got = append(got, st.Stage+":"+st.Skipped+":"+string(st.State))
		}
		if want := []string{"coordinators:done:Succeeded", "workers::Succeeded", "rest::Succeeded"}; !slices.Equal(got, want) {
			t.Errorf("stages %q, want %q", got, want)
		}
		if rec.Plan[0].Nodes["cp1"] != nil || len(rec.Plan[0].Waves) != 0 || rec.Plan[2].Nodes["cp1"].State != Done {
			t.Errorf("cp1 is not in the rest stage: %+v", rec.Plan)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1"}) {
			t.Errorf("reboots %q", got)
		}
		for _, line := range []string{"stage 1  coordinators  skipped: done", "stage 2  workers  reboot  w1", "stage 3  rest  reboot  cp1"} {
			if !out.has(line) {
				t.Errorf("no line %q in\n%s", line, out)
			}
		}
	})
}

// TestRestStage proves that nodes that no stage selects go through the rest stage.
func TestRestStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		c, e, out, req := stagesLab(t, d, workersStage, stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		rec, err := runAll(t, e, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if len(rec.Plan) != 2 || rec.Plan[1].Stage != "rest" || rec.Plan[1].Nodes["cp1"] == nil {
			t.Errorf("plan %+v", rec.Plan)
		}
		if got := reboots(c); !slices.Equal(got, []string{"w1", "cp1"}) {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestPlanDenied proves that a plan hook's DENIED refuses the run with its reason and message,
// before any node changes.
func TestPlanDenied(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		nodes := []*simnode.Node{stagesNode(t, "cp1", 9, d), stagesNode(t, "w1", 1, d)}
		nodes[0].Script = map[string][]string{"plan": {"DENIED DOWNGRADE_UNSUPPORTED acmedb 2 → 1 is a downgrade"}}
		c, e, _, req := stagesLab(t, d, workersStage, nodes...)
		rec, err := runAll(t, e, req)
		want := "plan refused by acmedb/plan on cp1 (acmedb/DOWNGRADE_UNSUPPORTED): acmedb 2 → 1 is a downgrade; nothing was changed"
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %s", err, want)
		}
		for _, ev := range c.Events() {
			if !strings.HasPrefix(ev, "hook ") {
				t.Errorf("the refused run changed a node: %q", ev)
			}
		}
		if rec.State != Failed {
			t.Errorf("state %s", rec.State)
		}
	})
}

// TestStagesRefused proves that a stage that the engine cannot deliver fails the run with the
// stage's name. Such stages are an image in a delivery, patches with an image, and only config in
// an upgrade that withholds config.
func TestStagesRefused(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		kind        Kind
		withhold    bool
		err         string
	}{
		{"image in a delivery", `{"name": "s", "select": "true", "image": "desired", "config": "desired"}`, KindDeliver, false,
			"it changes the image, which a delivery does not; chalkctl upgrade installs images"},
		{"patches with an image", `{"name": "s", "select": "true", "image": "desired", "config": {"patches": [{"kind": "Database", "name": "main", "patch": {}}]}}`, KindUpgrade, false,
			"it gives merge patches with the desired image, which the engine does not deliver; give the image with the desired config"},
		{"nothing", `{"name": "s", "select": "true", "image": "running"}`, KindUpgrade, false,
			"it keeps the image the nodes run and gives no config, so it changes nothing"},
		{"withheld config", `{"name": "s", "select": "true", "image": "running", "config": "desired"}`, KindUpgrade, true,
			"it delivers config alone, which the run withholds: below the admin role a node takes no config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := stagesDescriptor(t, "t")
				c, e, _, req := stagesLab(t, d, tc.stage, stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
				if tc.kind == KindDeliver {
					names := c.Cluster().NodeNames()
					req = Request{Kind: KindDeliver, Nodes: names, Named: names, All: names}
				}
				rec, err := e.Plan(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if tc.withhold {
					e.Withhold("config withheld")
				}
				_, _, err = e.Start(t.Context(), rec)
				if want := "the plan of acmedb: stage s: " + tc.err; err == nil || err.Error() != want {
					t.Errorf("err = %v, want %s", err, want)
				}
			})
		})
	}
}

// stageFront is a front end whose config is v2, or a version made from the patches for a node that
// a stage gives patches. It records the versions it delivered, for example "cp1=v2".
type stageFront struct {
	testFrontEnd
	e         *Engine
	mu        sync.Mutex
	delivered []string
}

func (f *stageFront) Version(_ context.Context, _ *client.Conn, node string) (string, error) {
	if patches := f.e.Patches(node); len(patches) > 0 {
		data, _ := json.Marshal(patches)
		return "patched " + string(data), nil
	}
	return "v2", nil
}

func (f *stageFront) Delivery(ctx context.Context, conn *client.Conn, node string, _ time.Duration) (*nodev1.ApplyConfigRequest, DeliveredConfig, error) {
	version, _ := f.Version(ctx, conn, node)
	f.mu.Lock()
	f.delivered = append(f.delivered, node+"="+version)
	f.mu.Unlock()
	return &nodev1.ApplyConfigRequest{Config: version}, DeliveredConfig{Version: version, Running: "v1"}, nil
}

func (f *stageFront) versions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.delivered)
}

// patchStage gives every node a patch of its Database's size and keeps the image it runs.
const patchStage = `{"name": "config", "select": "true", "image": "running",
	"config": {"patches": [{"kind": "Database", "name": "main", "patch": {"spec": {"size": 9}}}]}}`

// TestUpgradeWithAConfigStage covers an upgrade whose plan gives only config first, as merge
// patches on the running documents, and then the image. The coordinators get the config on trial,
// one at a time. The record has how each node was changed.
func TestUpgradeWithAConfigStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		c, e, out, req := stagesLab(t, d, patchStage+", "+coordinatorsStage+", "+workersStage,
			stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		front := &stageFront{e: e}
		e.FrontEnd = front
		rec, err := runAll(t, e, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		patched := `patched [{"kind":"Database","name":"main","patch":{"spec":{"size":9}}}]`
		if got := front.versions(); !slices.Equal(got, []string{"cp1=" + patched, "w1=" + patched}) {
			t.Errorf("deliveries %q", got)
		}
		var changes []string
		for _, ev := range c.Events() {
			if !strings.HasPrefix(ev, "hook ") {
				changes = append(changes, ev)
			}
		}
		want := []string{"apply cp1 on trial", "confirm cp1", "apply w1", "stage cp1", "activate cp1", "reboot cp1", "boot cp1", "stage w1", "activate w1", "reboot w1", "boot w1"}
		if !slices.Equal(changes, want) {
			t.Errorf("changes %q, want %q", changes, want)
		}
		if rec.Plan[0].Delivery != DeliveryLive || rec.Plan[0].Nodes["cp1"].Delivery != DeliveryLive || rec.Plan[1].Nodes["cp1"].Delivery != DeliveryReboot {
			t.Errorf("deliveries %s %s %s", rec.Plan[0].Delivery, rec.Plan[0].Nodes["cp1"].Delivery, rec.Plan[1].Nodes["cp1"].Delivery)
		}
		if !out.has("stage 1  config  live  cp1 → w1") {
			t.Errorf("lines\n%s", out)
		}
	})
}

// TestStageConstraints proves that the descriptor's constraints are checked before each stage
// against the cluster after it. A patch that breaks one refuses the stage before anything is
// delivered.
func TestStageConstraints(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptorWith(t, `"constraints": [{"name": "small", "rule": "cluster.nodes.all(n, n.config.documents.size() > 0 && n.after.config.documents.all(x, x.kind != 'Database' || x.spec.size < 5))", "message": "'the Database grows past 4'"}]`)
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		for _, n := range nodes {
			n.Config = "apiVersion: acme.dev/v1\nkind: Database\nmetadata: {name: main}\nspec:\n  size: 3\n"
		}
		c, e, _, req := stagesLab(t, d, patchStage+", "+workersStage, nodes...)
		e.FrontEnd = &stageFront{e: e}
		_, err := runAll(t, e, req)
		if err == nil || err.Error() != "stage config: constraint small: the Database grows past 4" {
			t.Fatalf("err = %v", err)
		}
		for _, ev := range c.Events() {
			if !strings.HasPrefix(ev, "hook ") {
				t.Errorf("the refused stage changed a node: %q", ev)
			}
		}
	})
}

// TestRecordedStages proves that a resume takes neither merge patches from the record alone nor a
// stage that may belong to another flavor.
func TestRecordedStages(t *testing.T) {
	nodes := map[string]*NodeRecord{"b1": {}}
	old := &Record{Policies: map[string]PolicySelection{"a": {}, "b": {}}, Plan: []Stage{
		{Stage: "patches", Select: "true", Nodes: nodes, Config: &orchestration.StageConfig{Patches: []orchestration.StagePatch{{Kind: "Database"}}}},
		{Stage: "other flavor", Select: "true", Nodes: map[string]*NodeRecord{"a1": {}}},
		{Stage: "no nodes", Select: "true"},
		{Stage: "image", Select: "true", Nodes: nodes},
	}}
	if got := recordedStages(old, []string{"b1"}); len(got) != 1 || got[0].Name != "image" {
		t.Errorf("recorded stages %+v", got)
	}
}

// TestResumeAfterAConfigStage proves that a resume continues with the first stage that the run did
// not finish. The finished config stage does not deliver again.
func TestResumeAfterAConfigStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		c, e, out, req := stagesLab(t, d, patchStage+", "+coordinatorsStage+", "+workersStage,
			stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		e.FrontEnd = &stageFront{e: e}
		ctx, cancel := context.WithCancel(t.Context())
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindReboot && ev.Node == "cp1" {
				cancel()
			}
		}
		first, err := runIn(ctx, e, req)
		if err == nil {
			t.Fatalf("the first run went through\n%s", out)
		}
		c.OnEvent = nil
		_, e2, out2 := acmeLab(t, d)
		e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
		front := &stageFront{e: e2}
		e2.FrontEnd = front
		req.Resume = first
		rec, err := resumeIn(t.Context(), e2, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out2)
		}
		if got := front.versions(); len(got) != 0 {
			t.Errorf("the resume delivered %q", got)
		}
		if rec.State != Succeeded || rec.Plan[0].State != Succeeded {
			t.Errorf("record %s, stage %s %s", rec.State, rec.Plan[0].Stage, rec.Plan[0].State)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1", "w1"}) {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestDeliveryWithPatches proves that a delivery's plan may give patches first and the desired
// config afterwards.
func TestDeliveryWithPatches(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := patchStage + `, {"name": "final", "select": "true", "image": "running", "config": "desired"}`
		c, e, out, _ := stagesLab(t, d, stages, stagesNode(t, "cp1", 9, d), stagesNode(t, "w1", 9, d))
		front := &stageFront{e: e}
		e.FrontEnd = front
		names := c.Cluster().NodeNames()
		rec, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: names, Named: names, All: names})
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		patched := `patched [{"kind":"Database","name":"main","patch":{"spec":{"size":9}}}]`
		if got := front.versions(); !slices.Equal(got, []string{"cp1=" + patched, "w1=" + patched, "cp1=v2", "w1=v2"}) {
			t.Errorf("deliveries %q", got)
		}
		if len(rec.Plan) != 2 {
			t.Errorf("plan %+v", rec.Plan)
		}
	})
}

// TestStagesDeliverAnUnchangedConfigOnce proves that a node named alone gets the config that it runs
// already only once, even if several stages of the plan give it the desired config. A stage that
// changes the config first makes up for that delivery, and so does one that repeats an activation
// that did not finish.
func TestStagesDeliverAnUnchangedConfigOnce(t *testing.T) {
	const desired = `{"name": "first", "select": "true", "image": "running", "config": "desired"},
		{"name": "second", "select": "true", "image": "running", "config": "desired"}`
	const patched = `{"name": "patched", "select": "true", "image": "running",
		"config": {"patches": [{"kind": "Database", "name": "main", "patch": {"spec": {"size": 9}}}]}}`
	for _, tc := range []struct {
		name, stages string
		activation   *nodev1.ConfigActivation
		deliveries   int
	}{
		{"desired twice", desired, nil, 1},
		{"patched before desired twice", patched + ",\n" + desired, nil, 2},
		{"desired twice after a failed activation", desired, &nodev1.ConfigActivation{State: nodev1.ActivationState_ACTIVATION_STATE_FAILED, TargetVersion: "v2"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := stagesDescriptor(t, "t")
				cp1 := stagesNode(t, "cp1", 9, d)
				cp1.Version, cp1.Activation = "v2", tc.activation
				c, e, out, _ := stagesLab(t, d, tc.stages, cp1, stagesNode(t, "w1", 9, d))
				e.FrontEnd = &stageFront{e: e}
				if _, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: []string{"cp1"}, Named: []string{"cp1"}, All: c.Cluster().NodeNames()}); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				applied := slices.DeleteFunc(c.Events(), func(ev string) bool { return !strings.HasPrefix(ev, "apply ") })
				if len(applied) != tc.deliveries {
					t.Errorf("%q, want %d deliveries\n%s", applied, tc.deliveries, out)
				}
				if !out.has("cp1 runs config v2 already") {
					t.Errorf("the last stage does not leave cp1 alone:\n%s", out)
				}
			})
		})
	}
}

// TestStagesRunANodesHooksAgain proves that a node's hooks run in each of its stages, and that a
// later stage does not get the stored results of an earlier one.
func TestStagesRunANodesHooksAgain(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := bytes.Replace(stagesDescriptor(t, "t"), []byte(`"phases": {`),
			[]byte(`"phases": {"beforeDelivery": {"actions": [{"hook": "uncordon", "on": "target"}]}, `), 1)
		stages := patchStage + `, {"name": "final", "select": "true", "image": "running", "config": "desired"}`
		c, e, out, _ := stagesLab(t, d, stages, stagesNode(t, "cp1", 9, d))
		e.FrontEnd = &stageFront{e: e}
		names := c.Cluster().NodeNames()
		if _, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: names, Named: names, All: names}); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		call := "uncordon on cp1 for cp1 (attempt 1): OK"
		if got := callsOf(c, "uncordon"); !slices.Equal(got, []string{call, call}) {
			t.Errorf("calls %q\n%s", got, out)
		}
	})
}

// TestResumeInTheRestStageReplaysHooks covers an upgrade that stops after cp1's uncordon answered,
// and its resume, which stops after w1's. Before each resume the done of the stopped stage comes to
// hold, so the stage's node moves to the rest stage. There it must get the stored result.
func TestResumeInTheRestStageReplaysHooks(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		cp1, w1 := stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)
		c, e, out, req := stagesLab(t, d, patchStage+`,
			{"name": "coordinators", "select": "role.coordinator", "image": "desired", "config": "desired", "done": "cluster.nodes.all(n, !n.status.acmedb.leader)"},
			{"name": "workers", "select": "!role.coordinator", "image": "desired", "config": "desired", "done": "cluster.nodes.exists(n, !n.status.acmedb.member)"}`, cp1, w1)
		e.FrontEnd = &stageFront{e: e}
		stopAfterUncordon := func(node string) context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			c.OnEvent = func(ev simnode.Event) {
				if ev.Kind == simnode.KindHook && ev.Hook == "uncordon" && ev.Node == node {
					cancel()
				}
			}
			return ctx
		}
		resume := func(ctx context.Context, rec *Record) (*Record, error) {
			_, next, _ := acmeLab(t, d)
			next.Nodes, next.Dial, next.Store, next.Say = c, c.Dial, e.Store, out.say
			next.FrontEnd = &stageFront{e: next}
			req.Resume = rec
			return resumeIn(ctx, next, req)
		}
		rec, err := runIn(stopAfterUncordon("cp1"), e, req)
		if err == nil {
			t.Fatalf("the first run went through\n%s", out)
		}
		unlock := c.Lock()
		cp1.Facts = map[string]any{"member": true, "leader": false}
		unlock()
		if rec, err = resume(stopAfterUncordon("w1"), rec); err == nil {
			t.Fatalf("the first resume went through\n%s", out)
		}
		unlock = c.Lock()
		w1.Facts = map[string]any{"member": false, "leader": false}
		unlock()
		if _, err := resume(t.Context(), rec); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		want := []string{
			"uncordon on cp1 for cp1 (attempt 1): OK", "uncordon on w1 for w1 (attempt 1): OK",
			"uncordon on cp1 (replayed): OK", "uncordon on w1 (replayed): OK",
		}
		if got := callsOf(c, "uncordon"); !slices.Equal(got, want) {
			t.Errorf("calls %q, want %q\n%s", got, want, out)
		}
	})
}

// TestDeliveryStages proves that a delivery plans from the running image of the first coordinator
// and follows the planned stages.
func TestDeliveryStages(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := `{"name": "workers", "select": "!role.coordinator", "image": "running", "config": "desired"},
			{"name": "coordinators", "select": "role.coordinator", "image": "running", "config": "desired"}`
		nodes := []*simnode.Node{stagesNode(t, "cp1", 9, d), stagesNode(t, "cp2", 9, d), stagesNode(t, "w1", 9, d)}
		c, e, out, _ := stagesLab(t, d, stages, nodes...)
		names := c.Cluster().NodeNames()
		rec, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: names, Named: names, All: names})
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if plans := callsOf(c, "plan"); len(plans) != 1 || !strings.HasPrefix(plans[0], "plan on cp1 with ") {
			t.Errorf("plan calls %q", plans)
		}
		var applied []string
		for _, ev := range c.Events() {
			if name, ok := strings.CutPrefix(ev, "apply "); ok {
				applied = append(applied, strings.TrimSuffix(name, " on trial"))
			}
		}
		if !slices.Equal(applied, []string{"w1", "cp1", "cp2"}) {
			t.Errorf("deliveries %q", applied)
		}
		if len(rec.Plan) != 2 || rec.Plan[0].Delivery != DeliveryLive {
			t.Errorf("plan %+v", rec.Plan)
		}
	})
}

// TestResumeReplans proves that a resume asks the plan hook again and continues with the stages
// that the run did not finish. This includes a stage whose nodes all run the image but one of which
// is still held. A plan that no longer starts with the run's stages is refused.
func TestResumeReplans(t *testing.T) {
	for _, tc := range []struct {
		name, stages, err string
	}{
		{"same plan", coordinatorsStage + ", " + workersStage, ""},
		// The hook has nothing left to split, for example because every node has the new version.
		{"no stages left", "", ""},
		{"changed plan", workersStage, ": coordinators, workers → workers; run the command again without --resume"},
		{"changed order", coordinatorsStage + `, {"name": "workers", "select": "!role.coordinator", "image": "desired", "order": [{"select": "true", "maxParallel": 1}]}`,
			": coordinators, workers → coordinators, workers; run the command again without --resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := stagesDescriptor(t, "t")
				nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
				c, e, out, req := stagesLab(t, d, coordinatorsStage+", "+workersStage, nodes...)
				ctx, cancel := context.WithCancel(t.Context())
				c.OnEvent = func(ev simnode.Event) {
					if ev.Kind == simnode.KindReboot && ev.Node == "cp1" {
						cancel()
					}
				}
				first, err := runIn(ctx, e, req)
				if err == nil {
					t.Fatalf("the first run went through\n%s", out)
				}
				c.OnEvent = nil
				unlock := c.Lock()
				for _, n := range nodes {
					setPlan(t, n, tc.stages)
				}
				unlock()
				_, e2, out2 := acmeLab(t, d)
				e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
				req.Resume = first
				rec, err := resumeIn(t.Context(), e2, req)
				if tc.err != "" {
					if err == nil || !strings.HasPrefix(err.Error(), "the plan changed since run lab-") || !strings.HasSuffix(err.Error(), tc.err) {
						t.Errorf("err = %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%v\n%s", err, out2)
				}
				if rec.Plans != 2 || rec.State != Succeeded {
					t.Errorf("plans %d, state %s", rec.Plans, rec.State)
				}
				if got := reboots(c); !slices.Equal(got, []string{"cp1", "w1"}) {
					t.Errorf("reboots %q", got)
				}
				// cp1 runs the image but is still held. Its stage still runs and releases it,
				// although all its nodes run the image.
				if got := callsOf(c, "uncordon"); len(got) != 2 || !strings.HasPrefix(got[0], "uncordon on cp1 ") {
					t.Errorf("uncordon calls %q", got)
				}
			})
		})
	}
}

// TestPlanBelowAdmin proves that an upgrade below the admin role can plan too. The plan hook gets
// the cluster's desired documents and each node's running config version. No node's config is read.
func TestPlanBelowAdmin(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		for _, n := range nodes {
			n.Config = databaseDoc(3)
		}
		c, e, out, req := stagesLab(t, d, coordinatorsStage+", "+workersStage, nodes...)
		c.Operator = true
		rec, err := runAll(t, e, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if rec.State != Succeeded || len(rec.Plan) != 2 {
			t.Errorf("record %s, plan %+v", rec.State, rec.Plan)
		}
		plans := callsOf(c, "plan")
		if len(plans) != 1 || !strings.Contains(plans[0], `"kind":"Database"`) || !strings.Contains(plans[0], `"spec":{"size":3}}],"version":""},"image":{}},"running":{"config":{"documents":[],"version":"v1"}`) {
			t.Errorf("plan calls %q", plans)
		}
	})
}

// TestRefusedReplanKeepsTheNodes proves that a resume with a changed plan is refused before the
// record changes. Each node keeps the state in which the resumed run left it.
func TestRefusedReplanKeepsTheNodes(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		c, e, out, req := stagesLab(t, d, coordinatorsStage+", "+workersStage, nodes...)
		ctx, cancel := context.WithCancel(t.Context())
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindReboot && ev.Node == "cp1" {
				cancel()
			}
		}
		first, err := runIn(ctx, e, req)
		if err == nil {
			t.Fatalf("the first run went through\n%s", out)
		}
		c.OnEvent = nil
		was := *resumedNode(first, "cp1")
		unlock := c.Lock()
		for _, n := range nodes {
			setPlan(t, n, workersStage)
		}
		unlock()
		_, e2, _ := acmeLab(t, d)
		e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
		req.Resume = first
		if _, err := resumeIn(t.Context(), e2, req); err == nil || !strings.HasPrefix(err.Error(), "the plan changed since run ") {
			t.Fatalf("err = %v", err)
		}
		rec, _, err := e.Store.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if nr := resumedNode(rec, "cp1"); nr == nil || nr.State != was.State || nr.Step != was.Step || nr.Held != was.Held {
			t.Errorf("cp1 after the refused resume %+v, was %+v", nr, was)
		}
		// The refused resume keeps the run's stages, so the next resume is compared with them too.
		if got := stageNames(rec.Plan); got != "coordinators, workers" {
			t.Errorf("stages after the refused resume: %s", got)
		}
		_, e3, _ := acmeLab(t, d)
		e3.Nodes, e3.Dial, e3.Store = c, c.Dial, e.Store
		req.Resume = rec
		if _, err := resumeIn(t.Context(), e3, req); err == nil || !strings.HasSuffix(err.Error(), ": coordinators, workers → workers; run the command again without --resume") {
			t.Errorf("second resume: err = %v", err)
		}
	})
}

// TestFirstStageReadsTheClusterAgain proves that a stage's requires uses the cluster's state when
// the stage starts, even for the first stage. A fact that changed after the plan read it counts.
func TestFirstStageReadsTheClusterAgain(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := `{"name": "all", "select": "true", "image": "desired", "requires": "cluster.nodes.all(n, !n.status.acmedb.leader)"}`
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		c, e, out, req := stagesLab(t, d, stages, nodes...)
		rec, err := e.Plan(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		unlock := c.Lock()
		nodes[0].Facts = map[string]any{"member": true, "leader": false}
		unlock()
		ctx, _, err := e.Start(t.Context(), rec)
		if err == nil {
			err = e.Run(ctx)
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}

// TestStageFailsOnAnUnreadNode proves that a stage with rules does not use old data. It fails if a
// node of the flavor was read before but cannot be read when the stage starts.
func TestStageFailsOnAnUnreadNode(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := coordinatorsStage + `, {"name": "workers", "select": "!role.coordinator", "image": "desired", "requires": "cluster.nodes.all(n, n.status.acmedb.member)"}`
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d), stagesNode(t, "w2", 1, d)}
		c, e, _, req := stagesLab(t, d, stages, nodes...)
		req.Nodes = []string{"cp1", "w1"}
		delete(req.Images, "w2")
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindReboot && ev.Node == "cp1" {
				nodes[2].Down = true
			}
		}
		_, err := runAll(t, e, req)
		if err == nil || !strings.HasPrefix(err.Error(), "stage workers: ") || !strings.Contains(err.Error(), "w2") {
			t.Fatalf("err = %v", err)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1"}) {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestStageRuleOfAnotherType proves that a stage rule that does not return a bool is refused before
// the first stage starts.
func TestStageRuleOfAnotherType(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		c, e, _, req := stagesLab(t, d, coordinatorsStage+`, {"name": "workers", "select": "!role.coordinator", "image": "desired", "requires": "1"}`,
			stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		_, err := runAll(t, e, req)
		if err == nil || err.Error() != "the plan of acmedb: stage workers: requires: 1 gives int, not a bool" {
			t.Errorf("err = %v", err)
		}
		if got := reboots(c); len(got) != 0 {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestDoneStageKeepsAHeldNode covers a held node of a resumed run whose stage is now skipped
// because it is done. The node keeps its record in the rest stage, and the resume releases it from
// that hold.
func TestDoneStageKeepsAHeldNode(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := `{"name": "coordinators", "select": "role.coordinator", "image": "desired", "done": "cluster.nodes.all(n, !n.status.acmedb.leader)"}, ` + workersStage
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		c, e, out, req := stagesLab(t, d, stages, nodes...)
		ctx, cancel := context.WithCancel(t.Context())
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindReboot && ev.Node == "cp1" {
				cancel()
			}
		}
		first, err := runIn(ctx, e, req)
		if err == nil {
			t.Fatalf("the first run went through\n%s", out)
		}
		c.OnEvent = nil
		was := *resumedNode(first, "cp1")
		unlock := c.Lock()
		nodes[0].Facts = map[string]any{"member": true, "leader": false}
		unlock()
		_, e2, out2 := acmeLab(t, d)
		e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
		var kept *NodeRecord
		e2.Say = func(format string, args ...any) {
			out2.say(format, args...)
			if strings.HasPrefix(fmt.Sprintf(format, args...), "stage 1  coordinators  skipped: done") {
				r := *e2.rec.Plan[len(e2.rec.Plan)-1].Nodes["cp1"]
				kept = &r
			}
		}
		req.Resume = first
		if _, err := resumeIn(t.Context(), e2, req); err != nil {
			t.Fatalf("%v\n%s", err, out2)
		}
		if kept == nil || kept.Held != was.Held || kept.Holds != was.Holds || kept.Step != was.Step || kept.Expect == nil {
			t.Errorf("cp1 in the rest stage %+v, was %+v", kept, was)
		}
		if got := reboots(c); !slices.Equal(got, []string{"cp1", "w1"}) {
			t.Errorf("reboots %q", got)
		}
	})
}

// TestResumeAfterADoneStage proves that a resume checks a stage again that was skipped because it
// was done. The nodes that the stage moved to the rest stage are still upgraded after the resume.
func TestResumeAfterADoneStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := `{"name": "coordinators", "select": "role.coordinator", "image": "desired", "done": "true"}, ` + workersStage
		c, e, out, req := stagesLab(t, d, stages, stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d))
		ctx, cancel := context.WithCancel(t.Context())
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindReboot && ev.Node == "w1" {
				cancel()
			}
		}
		first, err := runIn(ctx, e, req)
		if err == nil {
			t.Fatalf("the first run went through\n%s", out)
		}
		c.OnEvent = nil
		_, e2, out2 := acmeLab(t, d)
		e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
		req.Resume = first
		rec, err := resumeIn(t.Context(), e2, req)
		if err != nil {
			t.Fatalf("%v\n%s", err, out2)
		}
		if got := reboots(c); !slices.Equal(got, []string{"w1", "cp1"}) {
			t.Errorf("reboots %q, state %s", got, rec.State)
		}
	})
}

// TestFirstNodesByStage proves that for a node in several stages, each stage's own order decides
// whether it goes first. cp1 gets the patches on trial. The stage without its own order gives it
// the desired config for good.
func TestFirstNodesByStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptor(t, "t")
		stages := patchStage + `, {"name": "final", "select": "true", "image": "running", "config": "desired", "order": [{"select": "true"}]}`
		c, e, out, _ := stagesLab(t, d, stages, stagesNode(t, "cp1", 9, d), stagesNode(t, "w1", 9, d))
		e.FrontEnd = &stageFront{e: e}
		names := c.Cluster().NodeNames()
		if _, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: names, Named: names, All: names}); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		var applied []string
		for _, ev := range c.Events() {
			if strings.HasPrefix(ev, "apply ") {
				applied = append(applied, ev)
			}
		}
		if want := []string{"apply cp1 on trial", "apply w1", "apply cp1", "apply w1"}; !slices.Equal(applied, want) {
			t.Errorf("deliveries %q, want %q", applied, want)
		}
	})
}

// TestStageConstraintsOfWithheldConfig proves that a stage's constraints check the config that
// nodes have after it. An upgrade that withholds config does not change the running documents, so a
// constraint that the desired ones would break does not refuse it.
func TestStageConstraintsOfWithheldConfig(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := stagesDescriptorWith(t, `"constraints": [{"name": "small", "rule": "cluster.nodes.all(n, n.config.documents.size() > 0 && n.after.config.documents.all(x, x.kind != 'Database' || x.spec.size < 5))", "message": "'the Database grows past 4'"}]`)
		nodes := []*simnode.Node{stagesNode(t, "cp1", 1, d), stagesNode(t, "w1", 1, d)}
		for _, n := range nodes {
			n.Config = "apiVersion: acme.dev/v1\nkind: Database\nmetadata: {name: main}\nspec:\n  size: 3\n"
			n.Desired = "apiVersion: acme.dev/v1\nkind: Database\nmetadata: {name: main}\nspec:\n  size: 9\n"
		}
		_, e, out, req := stagesLab(t, d, coordinatorsStage+", "+workersStage, nodes...)
		e.Withhold("config withheld")
		if _, err := runAll(t, e, req); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}

// TestPlanGetsTheRunsFlags proves that the plan hook gets the descriptor's flags as typed values,
// from --set or else their defaults.
func TestPlanGetsTheRunsFlags(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		target := stagesDescriptorWith(t, `"holdNote": "t", "flags": {
			"allowDowngrade": {"type": "bool", "default": false, "help": "undo an upgrade some nodes have not reached"},
			"maxLag": {"type": "int", "default": 3, "help": "the lag a member may have"}}`)
		c, e, out, req := stagesLab(t, target, coordinatorsStage+", "+workersStage,
			stagesNode(t, "cp1", 9, target), stagesNode(t, "w1", 9, target))
		req.Set = Options{"acmedb": {"allowDowngrade": "true"}}
		if _, err := runAll(t, e, req); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		plans := callsOf(c, "plan")
		if len(plans) != 1 {
			t.Fatalf("plan calls %q", plans)
		}
		var args planArgs
		call := plans[0][strings.Index(plans[0], " with ")+len(" with "):]
		if err := json.Unmarshal([]byte(call[:strings.LastIndex(call, " (attempt")]), &args); err != nil {
			t.Fatal(err)
		}
		if want := map[string]any{"allowDowngrade": true, "maxLag": float64(3)}; !reflect.DeepEqual(args.Flags, want) {
			t.Errorf("the plan is given the flags %v, want %v", args.Flags, want)
		}
	})
}

// TestResumeAfterARolledBackTrial covers an upgrade that stopped with cp1's config on trial. The
// resume cannot confirm the trial and rolls it back. Once the cause is fixed, the next resume
// delivers the config again.
func TestResumeAfterARolledBackTrial(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := bytes.Replace(stagesDescriptor(t, "t"), []byte(`"phases": {`),
			[]byte(`"phases": {"delivered": {"gates": [{"hook": "serves", "on": "target"}]}, `), 1)
		hooks := simnode.Table(t, "acmedb", readHook[none, acmeFacts]("facts"), readHook[planArgs, planFacts]("plan"),
			writeHook[none]("uncordon"), readHook[none, none]("serves"))
		cp1 := stagesNode(t, "cp1", 1, d)
		cp1.Hooks = hooks
		setPlan(t, cp1, patchStage+", "+coordinatorsStage)
		c, e, _ := acmeLab(t, d, cp1)
		img := simnode.Image{ImageName: "t", Root: root(9), Orchestration: d, Hooks: hooks}
		c.Images = []simnode.Image{img}
		req := acmeUpgrade(c, img)
		e.FrontEnd = &stageFront{e: e}
		ctx, cancel := context.WithCancel(t.Context())
		c.OnEvent = func(ev simnode.Event) {
			if ev.Kind == simnode.KindApply {
				cancel()
			}
		}
		rec, err := runIn(ctx, e, req)
		if err == nil {
			t.Fatal("the first run went through")
		}
		c.OnEvent = nil
		resume := func(serves string) error {
			unlock := c.Lock()
			cp1.Script = map[string][]string{"serves": {serves}}
			unlock()
			_, e2, out := acmeLab(t, d)
			e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
			e2.FrontEnd = &stageFront{e: e2}
			req.Resume = rec
			rec, err = resumeIn(t.Context(), e2, req)
			t.Logf("resume while serves answers %s: %v\n%s", serves, err, out)
			return err
		}
		if err := resume("RETRY 5s"); err == nil {
			t.Fatal("the resume confirmed a trial whose gate did not pass")
		}
		if err := resume("OK"); err != nil {
			t.Errorf("the next resume did not deliver again: %v", err)
		}
	})
}
