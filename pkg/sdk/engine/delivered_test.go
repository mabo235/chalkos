package engine

import (
	"slices"
	"strings"
	"testing"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

const (
	uncordonTarget = `{"actions": [{"hook": "uncordon", "on": "target"}]}`
	desiredConfig  = `{"name": "final", "select": "true", "image": "running", "config": "desired"}`
)

// reserving returns the descriptor with uncordon as both the reserve and the release action.
func reserving(t *testing.T) []byte {
	return []byte(strings.Replace(string(stagesDescriptor(t, "t")), `"phases": {`,
		`"phases": {"beforeDelivery": `+uncordonTarget+`, "delivered": `+uncordonTarget+`, `, 1))
}

func deliverAll(c *simnode.Cluster) Request {
	names := c.Cluster().NodeNames()
	return Request{Kind: KindDeliver, Nodes: names, Named: names, All: names}
}

// resumeOn resumes rec with a new engine on the same cluster and store. versions are the configs
// that an upgrade gives its nodes with the image.
func resumeOn(t *testing.T, c *simnode.Cluster, e *Engine, d []byte, req Request, rec *Record, versions map[string]string) error {
	t.Helper()
	_, e2, out := acmeLab(t, d)
	e2.Nodes, e2.Dial, e2.Store = c, c.Dial, e.Store
	e2.FrontEnd = &stageFront{e: e2}
	req.Resume = rec
	planned, err := e2.Plan(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	giveConfigs(t, e2, versions)
	ctx, _, err := e2.Resume(t.Context(), planned)
	if err == nil {
		err = e2.Run(ctx)
	}
	t.Logf("resume: %v\n%s", err, out)
	return err
}

func giveConfigs(t *testing.T, e *Engine, versions map[string]string) {
	t.Helper()
	for name, v := range versions {
		if err := e.SetDelivery(name, &sdk.Delivery{Encoded: config.Encoded{Version: v}}, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDeliveredActions proves that the delivered actions run once the trial is confirmed, and not
// while the run leaves it open.
func TestDeliveredActions(t *testing.T) {
	hook := "hook uncordon on cp1 for cp1: OK"
	for _, tt := range []struct {
		name  string
		until Until
		want  []string
	}{
		{"confirmed", UntilConfirm, []string{hook, "apply cp1 on trial", "confirm cp1", hook}},
		{"trial left open", UntilDeliver, []string{hook, "apply cp1 on trial"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				d := reserving(t)
				c, e, out, _ := stagesLab(t, d, desiredConfig, stagesNode(t, "cp1", 9, d))
				req := deliverAll(c)
				req.Until = tt.until
				if _, err := runAll(t, e, req); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				got := slices.DeleteFunc(c.Events(), func(ev string) bool { return !slices.Contains(tt.want, ev) })
				if !slices.Equal(got, tt.want) {
					t.Errorf("events %q, want %q\n%s", got, tt.want, out)
				}
			})
		})
	}
}

// TestResumeRetriesADeniedRelease covers a release that answers DENIED once. The resume must ask the
// hook again.
func TestResumeRetriesADeniedRelease(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := reserving(t)
		cp1 := stagesNode(t, "cp1", 9, d)
		cp1.Script = map[string][]string{"uncordon": {"OK", "DENIED acmedb/BUSY busy", "OK"}}
		c, e, _, _ := stagesLab(t, d, desiredConfig, cp1)
		rec, err := runAll(t, e, deliverAll(c))
		if err == nil {
			t.Fatal("the first run went through")
		}
		if err := resumeOn(t, c, e, d, deliverAll(c), rec, nil); err != nil {
			t.Errorf("the resume got the stored answer: %v", err)
		}
		// The first run reserved and was denied the release, and the resume released.
		if got := callsOf(c, "uncordon"); len(got) != 3 {
			t.Errorf("calls %q, want 3", got)
		}
	})
}

// TestResumeReservesForASecondDelivery covers a run that released cp1 before cp2 failed. The resume
// finds cp1's activation unfinished and delivers again, which needs a new reservation.
func TestResumeReservesForASecondDelivery(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := reserving(t)
		cp1, cp2 := stagesNode(t, "cp1", 9, d), stagesNode(t, "cp2", 9, d)
		cp2.Script = map[string][]string{"uncordon": {"FAILED broken", "OK"}}
		c, e, _, _ := stagesLab(t, d, desiredConfig, cp1, cp2)
		rec, err := runAll(t, e, deliverAll(c))
		if err == nil {
			t.Fatal("the first run went through")
		}
		unlock := c.Lock()
		cp1.Activation = &nodev1.ConfigActivation{State: nodev1.ActivationState_ACTIVATION_STATE_FAILED, TargetVersion: "v2"}
		unlock()
		before := len(c.Events())
		if err := resumeOn(t, c, e, d, deliverAll(c), rec, nil); err != nil {
			t.Fatal(err)
		}
		events := c.Events()[before:]
		reserve, apply := slices.Index(events, "hook uncordon on cp1 for cp1: OK"), slices.Index(events, "apply cp1")
		if apply < 0 || reserve < 0 || reserve > apply {
			t.Errorf("cp1 got its second delivery without a reservation: reserve at %d, apply at %d", reserve, apply)
		}
	})
}

// TestResumeFinishesADoneStage covers a release that fails. By the resume, the stage's done holds and
// its requires no longer does.
func TestResumeFinishesADoneStage(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := reserving(t)
		cp1 := stagesNode(t, "cp1", 9, d)
		cp1.Script = map[string][]string{"uncordon": {"OK", "FAILED broken", "OK"}}
		stage := strings.Replace(patchStage, `"config",`, `"config", "requires": "cluster.nodes.exists(n, n.status.acmedb.leader)", "done": "cluster.nodes.all(n, !n.status.acmedb.leader)",`, 1)
		c, e, _, _ := stagesLab(t, d, stage+", "+desiredConfig, cp1)
		e.FrontEnd = &stageFront{e: e}
		rec, err := runAll(t, e, deliverAll(c))
		if err == nil {
			t.Fatal("the first run went through")
		}
		unlock := c.Lock()
		cp1.Facts = map[string]any{"member": true, "leader": false}
		unlock()
		before := len(c.Events())
		if err := resumeOn(t, c, e, d, deliverAll(c), rec, nil); err != nil {
			t.Fatalf("the resume is stuck: %v", err)
		}
		// The first event is the release of the patch stage, before the final stage reserves again.
		events := slices.DeleteFunc(c.Events()[before:], func(ev string) bool {
			return !strings.HasPrefix(ev, "hook uncordon") && !strings.HasPrefix(ev, "apply")
		})
		hook := "hook uncordon on cp1 for cp1: OK"
		if want := []string{hook, hook, "apply cp1 on trial", hook}; !slices.Equal(events, want) {
			t.Errorf("events %q, want %q", events, want)
		}
	})
}

// TestResumedUpgradeReleasesNothing covers nodes that get their config with the image. Nothing is
// reserved or released, also not on a resume after w2's boot was unhealthy.
func TestResumedUpgradeReleasesNothing(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		d := []byte(strings.Replace(string(stagesDescriptor(t, "t")), `"afterReboot"`, `"delivered"`, 1))
		w1, w2 := stagesNode(t, "w1", 1, d), stagesNode(t, "w2", 1, d)
		w2.Unhealthy = true
		c, e, _, req := stagesLab(t, d, workersStage, w1, w2)
		versions := map[string]string{"w1": "v2", "w2": "v2"}
		planned, err := e.Plan(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		giveConfigs(t, e, versions)
		ctx, _, err := e.Start(t.Context(), planned)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Run(ctx); err == nil {
			t.Fatal("the first run went through")
		}
		// The simulated nodes do not take the config from the image themselves.
		unlock := c.Lock()
		w1.Version, w2.Version, w2.Unhealthy = "v2", "v2", false
		unlock()
		if err := resumeOn(t, c, e, d, req, e.Record(), versions); err != nil {
			t.Fatal(err)
		}
		if got := callsOf(c, "uncordon"); len(got) != 0 {
			t.Errorf("the resume released nodes that the run never reserved: %q", got)
		}
	})
}
