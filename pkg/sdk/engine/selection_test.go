package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// TestResumePreservesHoldOnPolicyChange covers a stopped executor that left the first node drained.
// The target's root hash and name do not change, so only the policy comparison can detect the
// change.
func TestResumePreservesHoldOnPolicyChange(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := acmeDescriptor(t, drainAndUncordon)
		c, e, _ := acmeLab(t, d, acmeNodes(3, "")...)
		store := &MemoryStore{}
		e.Store = store
		ctx, crash := context.WithCancelCause(t.Context())
		defer crash(nil)
		c.OnCall = func(hook, _ string) {
			if hook == "drain" {
				crash(ErrFenced)
			}
		}
		req := acmeUpgrade(c, acmeImage(t, d), "db-1")
		if _, err := runIn(ctx, e, req); err == nil {
			t.Fatal("expected interrupted upgrade")
		}
		old, version, err := store.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		want := PolicySelection{Source: "target", APIVersion: orchestration.APIVersion, Digest: orchestration.Digest(d, acmeHooks(t))}
		if old.Policies["acmedb"] != want || !old.Plan[0].Nodes["db-1"].Held {
			t.Fatalf("interrupted record: %+v", old)
		}
		unlock := c.Lock()
		c.OnCall = nil
		unlock()
		changed := acmeDescriptor(t, `"holdNote":"different"`)
		for _, missing := range []bool{false, true} {
			_, next, _ := acmeLab(t, d)
			next.Nodes, next.Dial, next.Store, next.Executor = c, c.Dial, store, "controller"
			attempt := acmeUpgrade(c, acmeImage(t, changed), "db-1")
			previous := *old
			reason := "changed from " + want.String() + " to target " + orchestration.APIVersion + " " + orchestration.Digest(changed, acmeHooks(t))
			if missing {
				previous.Policies = nil
				reason = "did not record its orchestration policy"
			}
			attempt.Resume = &previous
			if _, err := resumeIn(t.Context(), next, attempt); err == nil || !strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "holds on db-1") {
				t.Fatalf("resume: %v", err)
			}
			saved, v, err := store.Load(t.Context())
			if err != nil || v != version || saved.Fence != old.Fence || !saved.Plan[0].Nodes["db-1"].Held || len(reboots(c)) != 0 || len(callsOf(c, "drain")) != 1 || len(callsOf(c, "uncordon")) != 0 {
				t.Fatalf("refusal changed the run: %v, events %v", err, c.Events())
			}
		}
		_, next, _ := acmeLab(t, d)
		next.Nodes, next.Dial, next.Store, next.Executor = c, c.Dial, store, "controller"
		req.Resume = old
		rec, err := resumeIn(t.Context(), next, req)
		if err != nil || rec.State != Succeeded || len(reboots(c)) != 1 || len(callsOf(c, "uncordon")) != 1 || rec.Policies["acmedb"] != want {
			t.Fatalf("restore policy: %v, events %v", err, c.Events())
		}
	})
}

func TestPolicyIdentity(t *testing.T) {
	p := PolicySelection{Source: "running", APIVersion: "v1", Digest: "sha256:0123456789ab00"}
	old := &Record{Policies: map[string]PolicySelection{"db": p}}
	for _, other := range []PolicySelection{
		{Source: "running", APIVersion: "v1", Digest: "sha256:0123456789ab01"},
		{Source: "running", APIVersion: "v2", Digest: p.Digest},
		{Source: "target", APIVersion: "v1", Digest: p.Digest},
		{Source: "recovery"},
		{Source: "running"},
	} {
		if err := samePolicies(old, &Record{Policies: map[string]PolicySelection{"db": other}}); err == nil {
			t.Errorf("accepted %v", other)
		}
	}
}

func TestReducedScopePolicies(t *testing.T) {
	p := PolicySelection{Source: "target", Digest: "same"}
	old := &Record{Policies: map[string]PolicySelection{"a": p, "b": p}, Plan: []Stage{{Nodes: map[string]*NodeRecord{"a1": {State: Done}, "b1": {State: Holding}}}}}
	next := &Record{Policies: map[string]PolicySelection{"b": p}, Plan: []Stage{{Nodes: map[string]*NodeRecord{"b1": {State: Pending}}}}}
	if err := sameInputs(old, next); err != nil {
		t.Fatal(err)
	}
	if err := samePolicies(old, next); err != nil {
		t.Fatal(err)
	}
	old.Plan[0].Select = "true"
	interrupted := *next
	if err := retainHookPlan(&interrupted, old); err != nil {
		t.Fatal(err)
	}
	if err := samePolicies(&interrupted, old); err != nil {
		t.Fatalf("restoring original scope after interruption: %v", err)
	}
	if err := samePolicies(&interrupted, next); err != nil {
		t.Fatalf("retrying reduced scope: %v", err)
	}
	next.Policies["b"] = PolicySelection{Source: "target", Digest: "changed"}
	if err := samePolicies(old, next); err == nil {
		t.Fatal("accepted changed policy for remaining node")
	}
	old.Plan[0].Nodes["a1"].State = Holding
	if err := sameInputs(old, next); err == nil {
		t.Fatal("omitted unfinished node")
	}
}
