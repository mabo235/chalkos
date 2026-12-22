package engine

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
)

// TestRecordRoundTrip proves that a store returns a run's record as it was saved, with camelCase
// field names. A record with only a fence has none of a run's fields.
func TestRecordRoundTrip(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 2, 10, 52, 2, 0, time.UTC)
	rec := &Record{
		APIVersion: APIVersion, ID: "lab-20261202-43", Cluster: "lab", Kind: KindUpgrade,
		Executor: "chalkctl/alice@x1#3f9a", State: Stopped, Started: at, Updated: at,
		Fence: RecordFence{Cluster: "lab", Generation: 43, Executor: "chalkctl/alice@x1#3f9a"},
		Inputs: Inputs{
			Command: "chalkctl upgrade", Until: UntilReboot, MaxUnavailable: 2, Timeout: "10m0s",
			Options:   Options{"test": {"allowDowntime": "true"}},
			Images:    map[string]ImageInput{"lab": {Nodes: []string{"w1"}, To: "ab", Source: "registry.lan/lab@sha256:ab"}},
			Documents: map[string]string{"w1": "v2"}, ConfigWithheld: true,
		},
		Plan: []Stage{{
			Stage: "upgrade", Delivery: DeliveryReboot, State: Stopped, Waves: [][]string{{"w1"}},
			Nodes: map[string]*NodeRecord{"w1": {
				Role: "member", State: Rebooting, Step: "ensure-booted", Held: true, Dispatched: at,
				Expect: &Expect{RootHash: "ab", NotBootID: "b1"},
				Trial:  &TrialRecord{Version: "v2", Previous: "v1", Deadline: at},
			}},
		}},
		Current: []string{"w1"},
		Choices: []Choice{{Step: "upgrade/w1/beforeReboot/drain", Node: "cp1"}},
		Trail:   TrailSummary{Last: "w1: rebooting into lab", Entries: 7},
		Resumes: []Resumed{{At: at, Fence: RecordFence{Cluster: "lab", Generation: 44}}},
		Reason:  "requested",
		Open:    []string{"w1: cordoned"},
	}
	s := &MemoryStore{}
	if _, err := s.Save(ctx, rec, ""); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, rec) {
		t.Errorf("loaded\n%+v\nsaved\n%+v", got, rec)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"maxUnavailable":2`, `"configWithheld":true`, `"notBootId":"b1"`, `"allowDowntime":"true"`, `"delivery":"reboot"`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("the record's JSON lacks %s: %s", field, data)
		}
	}
	bare, err := json.Marshal(&Record{APIVersion: APIVersion, Cluster: "lab", Fence: RecordFence{Cluster: "lab", Generation: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"apiVersion":"engine.chalkos.dev/v1alpha2","cluster":"lab","fence":{"cluster":"lab","generation":"1"}}`; string(bare) != want {
		t.Errorf("a fence's record is %s, want %s", bare, want)
	}
}

// TestEndTrial proves that EndTrial records how config confirm or config rollback ended a trial
// that the run left open. It does not change the record of another trial, even one of the same
// config.
func TestEndTrial(t *testing.T) {
	open := func(state RunState) *Record {
		return &Record{ID: "lab-1", State: state, Plan: []Stage{{Stage: "default", State: state, Nodes: map[string]*NodeRecord{
			"n1": {State: Trial, Step: "delivered", Expect: &Expect{Version: "v2"}, Trial: &TrialRecord{Version: "v2", Previous: "v1"}},
		}}}}
	}
	tr := &nodev1.ConfigTrial{Version: "v2", PreviousVersion: "v1"}
	rec := open(Succeeded)
	if !EndTrial(rec, "n1", tr, true) {
		t.Fatal("the confirmation of the run's trial changed nothing")
	}
	if nr := rec.Plan[0].Nodes["n1"]; nr.State != Done || nr.Step != "" || nr.Trial == nil || rec.State != Succeeded {
		t.Errorf("confirmed: run %s, node %+v", rec.State, nr)
	}
	if EndTrial(rec, "n1", tr, true) {
		t.Error("a node Done changed again")
	}

	rec = open(Succeeded)
	if !EndTrial(rec, "n1", tr, false) {
		t.Fatal("the rollback of the run's trial changed nothing")
	}
	if nr := rec.Plan[0].Nodes["n1"]; nr.State != Pending || nr.Step != "" || nr.Trial != nil || nr.Expect != nil || rec.State != RolledBack {
		t.Errorf("rolled back: run %s, node %+v", rec.State, nr)
	}

	// A run that stopped at its first delivery can still be resumed, and the node gets its delivery
	// again.
	rec = open(Stopped)
	if !EndTrial(rec, "n1", tr, false) || rec.State != Stopped || rec.Plan[0].Nodes["n1"].State != Pending {
		t.Errorf("a stopped run's rollback: run %s, node %+v", rec.State, rec.Plan[0].Nodes["n1"])
	}

	for _, tc := range []struct {
		rec               *Record
		name, version, of string
	}{{nil, "n1", "v2", "v1"}, {open(Succeeded), "n2", "v2", "v1"}, {open(Succeeded), "n1", "v3", "v1"}, {open(Succeeded), "n1", "v2", "v3"}} {
		if EndTrial(tc.rec, tc.name, &nodev1.ConfigTrial{Version: tc.version, PreviousVersion: tc.of}, true) {
			t.Errorf("EndTrial(%s, %s from %s) changed a record of another trial", tc.name, tc.version, tc.of)
		}
	}
}

func TestFallbackAfterInterruptedRetry(t *testing.T) {
	target := hex.EncodeToString(root(2))
	n := &NodeRecord{State: Rebooting, Held: true, Expect: &Expect{RootHash: target, NotBootID: "first"}}
	boot := &nodev1.BootStatus{BootId: "first", Failed: &nodev1.BootImage{RootHash: root(2)}}
	if n.FallbackObserved(target, boot) {
		t.Fatal("the previous failed slot counted as a second fallback before reboot")
	}
	boot.BootId = "second"
	if !n.FallbackObserved(target, boot) {
		t.Fatal("missed the fallback before the run could record it")
	}
	boot.Failed.RootHash = root(3)
	if n.FallbackObserved(target, boot) {
		t.Fatal("counted the failure of a different image")
	}
	n.State = FellBack
	if !n.FallbackObserved(target, nil) {
		t.Fatal("lost the recorded fallback when the node became unavailable")
	}
}

func TestFailedAtReleasedHoldAfterCompletedLiveStage(t *testing.T) {
	rec := &Record{
		ID:    "lab-1",
		Kind:  KindUpgrade,
		State: Failed,
		Plan: []Stage{
			{
				Stage: "control-plane",
				State: Succeeded,
				Nodes: map[string]*NodeRecord{
					"cp1": {State: Done, Trial: &TrialRecord{Version: "v2", Previous: "v1"}},
				},
			},
			{
				Stage: "kubelets",
				State: Failed,
				Nodes: map[string]*NodeRecord{
					"cp1": {State: NodeFailed, Step: "hold"},
					"w1":  {State: Pending},
				},
			},
		},
	}
	if !rec.FailedAtReleasedHold() {
		t.Fatal("historical Trial on a Done live-stage node must not block FailedAtReleasedHold")
	}
	rec.Plan[0].Nodes["cp1"].State = Pending
	if rec.FailedAtReleasedHold() {
		t.Fatal("a Trial on a node that is not Done must block FailedAtReleasedHold")
	}
}

func TestRecordWriterBoundary(t *testing.T) {
	rec := Record{APIVersion: APIVersion, Fence: RecordFence{Generation: ^uint64(0)}, Policies: map[string]PolicySelection{"db": {Source: "target"}}}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var old struct{ Fence struct{ Generation uint64 } }
	if err := json.Unmarshal(data, &old); err == nil {
		t.Fatal("pre-policy writer could decode the record")
	}
	var got Record
	if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, rec) {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	for _, raw := range []string{`{"apiVersion":"engine.chalkos.dev/v1alpha1","fence":{"generation":1}}`, `{"apiVersion":"future","fence":{"generation":"1"}}`} {
		if err := json.Unmarshal([]byte(raw), &got); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}
