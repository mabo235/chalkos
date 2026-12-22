package phase_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/phase"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

type nodeArgs struct {
	Node string `json:"node"`
}

// runner returns a Runner for the db flavor's descriptor desc on the nodes a, b and c. a and b are
// coordinators. The nodes answer the drain and revoke hooks from their scripts.
func runner(t *testing.T, desc string) (*phase.Runner, *simnode.Cluster) {
	t.Helper()
	drain := hook.Write("drain", func(context.Context, hook.Call, nodeArgs) hook.Result[hook.None] { return hook.OK(hook.None{}, "") }, hook.Reasons("GONE"))
	revoke := hook.Write("revoke", func(context.Context, hook.Call, nodeArgs) hook.Result[hook.None] { return hook.OK(hook.None{}, "") })
	table := simnode.Table(t, "db", drain, revoke)
	orch := `{"apiVersion": "orchestration.chalkos.dev/v1alpha1", "flavor": "db", "roles": {"coordinator": "node.name != 'c'"}, ` + desc + `}`
	b, err := orchestration.Load([]byte(orch), table)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := orchestration.Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	c := simnode.New("lab", []byte(orch), table, &simnode.Node{Name: "a"}, &simnode.Node{Name: "b"}, &simnode.Node{Name: "c"})
	r := &phase.Runner{Compiled: comp, Cluster: "lab", Run: "remove-c", Call: c.Call,
		Nodes: []phase.Node{{Name: "a"}, {Name: "b"}, {Name: "c"}}}
	return r, c
}

// The actions of the remove phase run in order. The first runs about the target on the first other
// coordinator that answers. The second runs on the target if its role says so. A RETRY is asked
// again after its delay, and a DENIED with a reason in done counts as OK.
func TestRemoveActions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runner(t, `"phases": {"remove": {"actions": [
			{"hook": "drain", "on": {"anyOf": "role.coordinator && node.name != target.name"}, "args": {"node": "target.name"}, "done": ["GONE"]},
			{"hook": "drain", "on": "target", "when": "role.coordinator", "args": {"node": "'self'"}}]}}`)
		c.Nodes["a"].Script = map[string][]string{"drain": {"RETRY 30s draining", "DENIED GONE already drained"}}
		var said []string
		r.Say = func(format string, args ...any) { said = append(said, strings.TrimSpace(fmt.Sprintf(format, args...))) }
		start := time.Now()
		if err := r.Actions(fenced(t), "remove", orchestration.PlaceStep, r.Compiled.Bundle.Descriptor.Phases["remove"].Actions, "b", nil); err != nil {
			t.Fatal(err)
		}
		want := []string{`drain on a: RETRY "draining"`, `drain on a: DENIED db/GONE (done) "already drained"`, `drain on b: OK ""`}
		if !slices.Equal(said, want) || time.Since(start) != 30*time.Second {
			t.Errorf("said %q after %s, want %q after 30s", said, time.Since(start), want)
		}
		if err := r.Actions(fenced(t), "remove", orchestration.PlaceStep, r.Compiled.Bundle.Descriptor.Phases["remove"].Actions[1:], "c", nil); err != nil {
			t.Fatal(err)
		}
		for _, call := range c.Calls() {
			if strings.Contains(call, " on c") {
				t.Errorf("c, no coordinator, ran %s", call)
			}
		}
	})
}

// The revoke phase can read entry. A DENIED whose reason is not in done stops it.
func TestRevokeActions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runner(t, `"phases": {"revoke": {"actions": [
			{"hook": "revoke", "on": {"anyOf": "role.coordinator"}, "args": {"node": "entry.retired && entry.issuedBefore < timestamp('2030-01-01T00:00:00Z') ? entry.name : ''"}}]}}`)
		actions := r.Compiled.Bundle.Descriptor.Phases["revoke"].Actions
		entry := map[string]any{"entry": map[string]any{"name": "w5", "issuedBefore": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "retired": true}}
		if err := r.Actions(fenced(t), "revoke", orchestration.PlaceRevoke, actions, "", entry); err != nil {
			t.Fatal(err)
		}
		if calls := c.Calls(); len(calls) != 1 || !strings.Contains(calls[0], `revoke on a with {"node":"w5"}`) {
			t.Errorf("calls %q", calls)
		}
		// This needs another run ID: the same one would get the answer the node kept.
		c.Nodes["a"].Script, r.Run = map[string][]string{"revoke": {"DENIED BUSY not now"}}, "revoke-w5-again"
		if err := r.Actions(fenced(t), "revoke", orchestration.PlaceRevoke, actions, "", entry); err == nil || !strings.Contains(err.Error(), "revoke denied it: db/BUSY: not now") {
			t.Errorf("a DENIED: %v", err)
		}
	})
}

// fenced returns the test's context with a fence of the cluster lab, which write hooks need.
func fenced(t *testing.T) context.Context {
	return client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 1})
}
