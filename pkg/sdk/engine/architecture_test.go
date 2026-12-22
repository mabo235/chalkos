package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// arm64Hooks returns acmedb's hook table as an arm64 build has it, with other program paths.
func arm64Hooks(t *testing.T) []byte {
	return bytes.ReplaceAll(acmeHooks(t), []byte("/nix/store/aaaa-"), []byte("/nix/store/bbbb-"))
}

// mixedNodes returns the x86-64 nodes db-1 and db-2 and the arm64 node db-3, whose image has the
// descriptor.
func mixedNodes(t *testing.T, descriptor []byte) []*simnode.Node {
	nodes := acmeNodes(3, "")
	nodes[0].Architecture, nodes[1].Architecture = "x86-64", "x86-64"
	arm := nodes[2]
	arm.Architecture, arm.Running = "arm64", root(0x11)
	arm.Orchestration, arm.Hooks = descriptor, arm64Hooks(t)
	return nodes
}

// mixedUpgrade returns a request that upgrades every node to the image acme-2 of its architecture.
// The arm64 image has the descriptor arm64.
func mixedUpgrade(t *testing.T, c *simnode.Cluster, x86, arm64 []byte) Request {
	img := acmeImage(t, x86)
	img.Architecture = "x86-64"
	req := acmeUpgrade(c, img)
	img.Architecture, img.Root, img.Orchestration, img.Hooks = "arm64", root(0x12), arm64, arm64Hooks(t)
	req.Images["db-3"] = img
	unlock := c.Lock()
	defer unlock()
	c.Images = []simnode.Image{req.Images["db-1"].(simnode.Image), img}
	return req
}

// mixedPolicy is the selection for the descriptor on both architectures.
func mixedPolicy(t *testing.T, source string, d []byte) PolicySelection {
	b, err := orchestration.Load(d, acmeHooks(t))
	if err != nil {
		t.Fatal(err)
	}
	return PolicySelection{
		Source: source, APIVersion: orchestration.APIVersion, Digest: b.PolicyDigest,
		Digests: "arm64=" + orchestration.Digest(d, arm64Hooks(t)) + ",x86-64=" + b.Digest,
	}
}

// TestMixedUpgrade upgrades nodes of two architectures in one run. The record lists the image of
// each architecture.
func TestMixedUpgrade(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, drainAndUncordon)
		c, e, out := acmeLab(t, d, mixedNodes(t, d)...)
		rec, err := runAll(t, e, mixedUpgrade(t, c, d, d))
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := reboots(c); len(got) != 3 {
			t.Errorf("rebooted %q", got)
		}
		for name, hooks := range map[string][]byte{"db-1": acmeHooks(t), "db-3": arm64Hooks(t)} {
			o, err := e.Observe(t.Context(), name, true)
			if err != nil {
				t.Fatal(err)
			}
			if o.Bundle == nil || o.Bundle.Digest != orchestration.Digest(d, hooks) {
				t.Errorf("%s runs the bundle %+v", name, o.Bundle)
			}
		}
		if got := slices.Sorted(maps.Keys(rec.Inputs.Images)); !slices.Equal(got, []string{"acme-2 (arm64)", "acme-2 (x86-64)"}) {
			t.Errorf("images %q", got)
		}
		if arm := rec.Inputs.Images["acme-2 (arm64)"]; arm.Architecture != "arm64" || arm.To != hex.EncodeToString(root(0x12)) || !slices.Equal(arm.Nodes, []string{"db-3"}) {
			t.Errorf("arm64 image %+v", arm)
		}
		if got, want := rec.Policies["acmedb"], mixedPolicy(t, "target", d); got != want {
			t.Errorf("policy %+v, want %+v", got, want)
		}
	})
}

// TestMixedDelivery delivers config to nodes of two architectures in one run.
func TestMixedDelivery(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		c, e, out := acmeLab(t, d, mixedNodes(t, d)...)
		names := c.Cluster().NodeNames()
		rec, err := runAll(t, e, Request{Kind: KindDeliver, Nodes: names, All: names})
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got, want := rec.Policies["acmedb"], mixedPolicy(t, "running", d); got != want || rec.State != Succeeded {
			t.Errorf("state %s, policy %+v, want %+v", rec.State, got, want)
		}
	})
}

// TestMixedRollback rolls each node back to the previous image of its architecture.
func TestMixedRollback(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		nodes := mixedNodes(t, d)
		for _, n := range nodes {
			n.Previous = root(0)
		}
		nodes[2].Previous = root(0x10)
		c, e, out := acmeLab(t, d, nodes...)
		rec, err := runAll(t, e, Request{Kind: KindRollback, All: c.Cluster().NodeNames(), Until: UntilReboot, MaxUnavailable: 1})
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		want := map[string]string{"arm64": hex.EncodeToString(root(0x10)), "x86-64": hex.EncodeToString(root(0))}
		if !maps.Equal(rec.Inputs.RollbackImages, want) || rec.Inputs.RollbackTo != "" {
			t.Errorf("records %q and %q, want %q", rec.Inputs.RollbackImages, rec.Inputs.RollbackTo, want)
		}
		unlock := c.Lock()
		defer unlock()
		for name, prev := range map[string][]byte{"db-1": root(0), "db-2": root(0), "db-3": root(0x10)} {
			if !bytes.Equal(c.Nodes[name].Running, prev) {
				t.Errorf("%s runs %x, want %x", name, c.Nodes[name].Running, prev)
			}
		}
	})
}

// TestMixedRollbackResume resumes a rollback that already booted a node into an older chalkd, which
// does not report its architecture.
func TestMixedRollbackResume(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, drainAndUncordon)
		nodes := mixedNodes(t, d)
		for _, n := range nodes {
			n.Previous = root(0)
		}
		nodes[2].Previous = root(0x10)
		c, e, _ := acmeLab(t, d, nodes...)
		store := &MemoryStore{}
		e.Store = store
		ctx, crash := context.WithCancelCause(t.Context())
		defer crash(nil)
		drains := 0
		c.OnCall = func(hook, _ string) {
			if hook == "drain" {
				if drains++; drains == 2 {
					crash(ErrFenced)
				}
			}
		}
		req := Request{Kind: KindRollback, All: c.Cluster().NodeNames(), Until: UntilReboot, MaxUnavailable: 1}
		if _, err := runIn(ctx, e, req); err == nil {
			t.Fatal("the rollback was not interrupted")
		}
		old, _, err := store.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		unlock := c.Lock()
		c.OnCall = nil
		rolledBack := 0
		for _, n := range c.Nodes {
			if bytes.Equal(n.Running, root(0)) || bytes.Equal(n.Running, root(0x10)) {
				n.Architecture = ""
				rolledBack++
			}
		}
		unlock()
		if rolledBack != 1 {
			t.Fatalf("%d nodes rolled back before the interruption, want 1", rolledBack)
		}
		_, next, out := acmeLab(t, d)
		next.Nodes, next.Dial, next.Store = c, c.Dial, store
		req.Resume = old
		rec, err := resumeIn(t.Context(), next, req)
		if err != nil || rec.State != Succeeded {
			t.Errorf("resume = %+v, %v\n%s", rec, err, out)
		}
	})
}

// TestSamePolicyPerArchitecture compares each architecture with its own recorded bundle.
func TestSamePolicyPerArchitecture(t *testing.T) {
	policy := func(digest, digests string) PolicySelection {
		return PolicySelection{Source: "running", APIVersion: orchestration.APIVersion, Digest: digest, Digests: digests}
	}
	for name, tc := range map[string]struct {
		old, now PolicySelection
		same     bool
	}{
		"unchanged":                          {policy("P", "arm64=A,x86-64=X"), policy("P", "arm64=A,x86-64=X"), true},
		"one architecture left":              {policy("P", "arm64=A,x86-64=X"), policy("X", "x86-64=X"), true},
		"arm64 changed to the x86-64 bundle": {policy("P", "arm64=A,x86-64=X"), policy("X", "arm64=X,x86-64=X"), false},
		"only arm64 left, and changed":       {policy("P", "arm64=A,x86-64=X"), policy("X", "arm64=X"), false},
		"a shared bundle split":              {policy("X", "arm64=X,x86-64=X"), policy("P", "arm64=A,x86-64=X"), false},
		"record of an older release":         {policy("X", ""), policy("X", "x86-64=X"), true},
		"older release, changed":             {policy("X", ""), policy("Y", "x86-64=Y"), false},
	} {
		if got := tc.old.same(tc.now); got != tc.same {
			t.Errorf("%s: same = %v", name, got)
		}
	}
}

// TestMixedRecordVersion writes the record of a run over several architectures in a version that older
// releases refuse, and any other record in the version they read.
func TestMixedRecordVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		rec  Record
		want string
	}{
		"one architecture": {Record{Policies: map[string]PolicySelection{"db": {Digests: "x86-64=X"}}}, APIVersion},
		"mixed policy":     {Record{Policies: map[string]PolicySelection{"db": {Digests: "arm64=A,x86-64=X"}}}, mixedAPIVersion},
		"mixed rollback":   {Record{Inputs: Inputs{RollbackImages: map[string]string{"arm64": "a", "x86-64": "b"}}}, mixedAPIVersion},
		"no longer mixed":  {Record{APIVersion: mixedAPIVersion}, APIVersion},
	} {
		data, err := json.Marshal(tc.rec)
		if err != nil {
			t.Fatal(err)
		}
		var got Record
		if err := json.Unmarshal(data, &got); err != nil || got.APIVersion != tc.want {
			t.Errorf("%s: version %q, %v, want %q", name, got.APIVersion, err, tc.want)
		}
	}
}

// TestMixedResume stops an upgrade after its first drain. A resume continues it, also without the
// arm64 node. It is refused if the policy of either architecture changed.
func TestMixedResume(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		only   []string
		refuse string
	}{
		"same":            {},
		"one node":        {only: []string{"db-1"}},
		"changed policy":  {change: "policy", refuse: "orchestration policy for acmedb changed"},
		"changed program": {change: "program", refuse: "orchestration policy for acmedb changed"},
	} {
		t.Run(name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := acmeDescriptor(t, drainAndUncordon)
				c, e, _ := acmeLab(t, d, mixedNodes(t, d)...)
				store := &MemoryStore{}
				e.Store = store
				ctx, crash := context.WithCancelCause(t.Context())
				defer crash(nil)
				c.OnCall = func(hook, _ string) {
					if hook == "drain" {
						crash(ErrFenced)
					}
				}
				req := mixedUpgrade(t, c, d, d)
				if _, err := runIn(ctx, e, req); err == nil {
					t.Fatal("the upgrade was not interrupted")
				}
				old, _, err := store.Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				unlock := c.Lock()
				c.OnCall = nil
				unlock()
				_, next, out := acmeLab(t, d)
				next.Nodes, next.Dial, next.Store = c, c.Dial, store
				switch tc.change {
				case "policy":
					other := acmeDescriptor(t, drainAndUncordon+`, "holdNote": "different"`)
					req = mixedUpgrade(t, c, other, other)
				case "program":
					img := req.Images["db-3"].(simnode.Image)
					img.Hooks = bytes.ReplaceAll(img.Hooks, []byte("/nix/store/bbbb-"), []byte("/nix/store/cccc-"))
					req.Images["db-3"] = img
				}
				if tc.only != nil {
					req.Nodes = tc.only
					maps.DeleteFunc(req.Images, func(node string, _ Image) bool { return !slices.Contains(tc.only, node) })
				}
				req.Resume = old
				rec, err := resumeIn(t.Context(), next, req)
				switch {
				case tc.refuse != "":
					if err == nil || !strings.Contains(err.Error(), tc.refuse) {
						t.Errorf("err = %v, want %q", err, tc.refuse)
					}
				case err != nil:
					t.Errorf("%v\n%s", err, out)
				case rec.State != Succeeded:
					t.Errorf("state %s", rec.State)
				}
			})
		})
	}
}

// TestMixedRefusals refuses nodes whose bundles are not one policy.
func TestMixedRefusals(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, nodes []*simnode.Node){
		"another policy on arm64": func(t *testing.T, nodes []*simnode.Node) {
			nodes[2].Orchestration = acmeDescriptor(t, `"holdNote": "different"`)
		},
		"another hook sandbox on arm64": func(t *testing.T, nodes []*simnode.Node) {
			nodes[2].Hooks = bytes.Replace(nodes[2].Hooks, []byte(`"role":`), []byte(`"sandbox":{"PrivateNetwork":true},"role":`), 1)
		},
		"two hook versions on x86-64": func(t *testing.T, nodes []*simnode.Node) {
			nodes[1].Orchestration, nodes[1].Hooks = nodes[2].Orchestration, arm64Hooks(t)
		},
		"a node that does not report its architecture": func(t *testing.T, nodes []*simnode.Node) {
			nodes[2].Architecture = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := acmeDescriptor(t, "")
				nodes := mixedNodes(t, d)
				change(t, nodes)
				c, e, _ := acmeLab(t, d, nodes...)
				_, err := e.Plan(t.Context(), Request{Kind: KindReboot, Nodes: []string{"db-1"}, All: c.Cluster().NodeNames()})
				if err == nil || !strings.Contains(err.Error(), "the nodes of the acmedb flavor run different orchestration descriptors: ") {
					t.Errorf("err = %v", err)
				}
			})
		})
	}
}

// TestImageOfAnotherArchitecture refuses an upgrade that gives a node an image it cannot run.
func TestImageOfAnotherArchitecture(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, "")
		c, e, _ := acmeLab(t, d, mixedNodes(t, d)...)
		req := mixedUpgrade(t, c, d, d)
		req.Images["db-3"] = req.Images["db-1"]
		if _, err := e.Plan(t.Context(), req); err == nil || !strings.Contains(err.Error(), "db-3 is an arm64 node, but gets the image acme-2 for x86-64") {
			t.Errorf("err = %v", err)
		}
	})
}
