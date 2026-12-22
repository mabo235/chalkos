package simnode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simrand"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

type none = hook.None

func ok(name string) hook.Handler {
	return hook.Read(name, func(context.Context, hook.Call, none) hook.Result[none] { return hook.OK(none{}, "") })
}

func TestFakes(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		hooks := Table(t, "acmedb", ok("quorum"))
		c := New("lab", []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`), hooks,
			&Node{Name: "db-1", Running: []byte{1}, Script: map[string][]string{"quorum": {"RETRY 2s", "OK"}}})
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		run := func() string {
			var resp *hookv1.RunResponse
			if err := c.Call(ctx, "db-1", func(conn *client.Conn) (err error) {
				resp, err = hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "quorum", Attempt: 1})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return resp.Result.String()
		}
		if got := []string{run(), run(), run()}; !slices.Equal(got, []string{"RESULT_RETRY", "RESULT_OK", "RESULT_OK"}) {
			t.Errorf("answers %v, want RETRY, OK, OK", got)
		}

		var contract *nodev1.ContractResponse
		var st *nodev1.StatusResponse
		err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			var err error
			if contract, err = conn.Contract(ctx, &nodev1.ContractRequest{}); err != nil {
				return err
			}
			c.Nodes["db-1"].Staged = []byte{2}
			if _, err := conn.ActivateImage(ctx, &nodev1.ActivateImageRequest{RootHash: []byte{2}}); err != nil {
				return err
			}
			if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
				return err
			}
			st, err = conn.Status(ctx, &nodev1.StatusRequest{})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(contract.Hooks) != string(hooks) || contract.DescriptorDigest == "" {
			t.Errorf("the contract serves hooks %q and digest %q", contract.Hooks, contract.DescriptorDigest)
		}
		if string(st.Boot.Running.RootHash) != "\x02" || st.Boot.BootId != "1" {
			t.Errorf("after the reboot it runs %x in boot %s, want 02 in boot 1", st.Boot.Running.RootHash, st.Boot.BootId)
		}

		stale := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 1})
		err = c.Call(stale, "db-1", func(conn *client.Conn) error {
			_, err := conn.Reboot(stale, &nodev1.RebootRequest{})
			return err
		})
		if !client.IsReason(err, reason.StaleFence) {
			t.Errorf("a stale fence's reboot: %v, want STALE_FENCE", err)
		}
	})
}

// A node uses the bundle of the image that it boots into, and the hooks of its own table. Dial does
// not reach a node that is Down.
func TestFakeNodesOwnBundles(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		hooks := Table(t, "acmedb", ok("quorum"))
		own := Table(t, "acmedb", ok("own"))
		staged := []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb","holdNote":"fenced"}`)
		c := New("lab", []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`), hooks,
			&Node{Name: "db-1", Running: []byte{1}, Staged: []byte{2}, Active: true, StagedOrchestration: staged, StagedHooks: own},
			&Node{Name: "db-2", Running: []byte{1}, Down: true})
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		var contract *nodev1.ContractResponse
		var resp *hookv1.RunResponse
		err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
				return err
			}
			var err error
			if contract, err = conn.Contract(ctx, &nodev1.ContractRequest{}); err != nil {
				return err
			}
			resp, err = hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "own", Attempt: 1})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(contract.Orchestration) != string(staged) || string(contract.Hooks) != string(own) || resp.Result != hookv1.RunResponse_RESULT_OK {
			t.Errorf("after the reboot it serves %s and answers %v", contract.Orchestration, resp.Result)
		}
		if _, err := c.Dial(ctx, "db-2"); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("Dial of a node that is down: %v", err)
		}
	})
}

// This covers three behaviours of chalkd:
//   - A trial past its deadline is rolled back before a confirmation, which is then refused.
//   - After a reboot into another image, the previous image keeps its bundle in the inactive slot.
//   - A node of another flavor runs none of the cluster's hooks.
func TestFakeTrialsBundlesAndFlavors(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		hooks := Table(t, "acmedb", ok("quorum"))
		orch := []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`)
		c := New("lab", orch, hooks,
			&Node{Name: "db-1", Running: []byte{1}, Staged: []byte{2}, Active: true, Version: "v1"},
			&Node{Name: "other", Flavor: "other", Running: []byte{1}})
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			if _, err := conn.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Config: "v2", Try: durationpb.New(time.Minute)}); err != nil {
				return err
			}
			time.Sleep(2 * time.Minute)
			if _, err := conn.ConfirmConfig(ctx, &nodev1.ConfirmConfigRequest{Version: "v2"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("a confirmation after the deadline: %v", err)
			}
			if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
				return err
			}
			staged, err := conn.Contract(ctx, &nodev1.ContractRequest{Staged: true})
			if err != nil {
				return err
			}
			if string(staged.Orchestration) != string(orch) {
				t.Errorf("the staged contract after the reboot has orchestration %q", staged.Orchestration)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Call(ctx, "other", func(conn *client.Conn) error {
			_, err := hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "quorum", Attempt: 1})
			return err
		})
		if !client.IsReason(err, reason.HookArgs) {
			t.Errorf("a hook on a node of another flavor: %v", err)
		}
	})
}

// A staged call runs the hooks of the staged image, and a normal call those of the running image.
func TestFakeStagedHooks(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c := New("lab", []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`), Table(t, "acmedb", ok("quorum")),
			&Node{Name: "db-1", Running: []byte{1}, Staged: []byte{2}, StagedHooks: Table(t, "acmedb", ok("new-hook"))})
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		run := func(staged bool) error {
			return c.Call(ctx, "db-1", func(conn *client.Conn) error {
				_, err := hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "new-hook", Attempt: 1, Staged: staged})
				return err
			})
		}
		if err := run(true); err != nil {
			t.Errorf("the staged image's hook: %v", err)
		}
		if err := run(false); !client.IsReason(err, reason.HookArgs) {
			t.Errorf("the staged image's hook on the running image: %v", err)
		}
	})
}

// A node's contract has the flavor facts of its running image. A reboot into the staged image swaps
// them with those of the staged image. A RETRY without a delay is asked again at once.
func TestFakeFlavorFactsAndBareRetry(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		facts := func(v string) []byte { return []byte(`{"name": "` + v + `"}`) }
		c := New("lab", []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`), Table(t, "acmedb", ok("quorum")),
			&Node{Name: "db-1", Running: []byte{1}, FlavorFacts: facts("one"), Script: map[string][]string{"quorum": {"RETRY"}}})
		c.Images = []Image{{ImageName: "two", Root: []byte{2}, FlavorFacts: facts("two")}}
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		var running []string
		var retry *hookv1.RunResponse
		err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			contract := func() error {
				resp, err := conn.Contract(ctx, &nodev1.ContractRequest{})
				if err == nil {
					var v struct{ Name string }
					err = json.Unmarshal(resp.FlavorFacts, &v)
					running = append(running, v.Name)
				}
				return err
			}
			if err := contract(); err != nil {
				return err
			}
			c.Nodes["db-1"].Staged, c.Nodes["db-1"].Active, c.Nodes["db-1"].StagedFlavorFacts = []byte{2}, true, c.Images[0].FlavorFacts
			if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
				return err
			}
			if err := contract(); err != nil {
				return err
			}
			var err error
			retry, err = hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "quorum", Attempt: 1})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(running, []string{"one", "two"}) {
			t.Errorf("the running image's facts were %q, want one, then two", running)
		}
		if retry.Result != hookv1.RunResponse_RESULT_RETRY || retry.RetryAfter != nil {
			t.Errorf("a bare RETRY answers %v after %v", retry.Result, retry.RetryAfter)
		}
		if !bytes.Equal(c.Images[0].Facts(), c.Images[0].FlavorFacts) {
			t.Error("an image's Facts are not its FlavorFacts")
		}
	})
}

// The history has each request, change and hook call with its virtual time, and OnEvent receives
// the same events. Events and Calls return them as text. Events leaves out requests and replays. A
// node parses each hook table only once.
func TestHistory(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		hooks := Table(t, "acmedb", ok("quorum"), hook.Write("drain", func(context.Context, hook.Call, none) hook.Result[none] { return hook.OK(none{}, "") }))
		c := New("lab", nil, hooks, &Node{Name: "db-1", Running: []byte{1}})
		var heard []Kind
		c.OnEvent = func(e Event) { heard = append(heard, e.Kind) }
		start := time.Now()
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		if err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			hooks := hookv1connect.NewHookServiceClient(conn.RPC())
			if _, err := hooks.Run(ctx, &hookv1.RunRequest{Hook: "quorum", Target: "db-2", Attempt: 1}); err != nil {
				return err
			}
			time.Sleep(time.Minute)
			if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
				return err
			}
			for range 2 {
				if _, err := hooks.Run(ctx, &hookv1.RunRequest{Hook: "drain", Run: "r1", Step: "s1", Attempt: 1}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range c.History() {
			got = append(got, fmt.Sprintf("%v %s", e.At.Sub(start), e))
		}
		want := []string{
			"0s request db-1 Run", "0s hook quorum on db-1 for db-2: OK",
			"1m0s request db-1 Reboot", "1m0s reboot db-1", "1m0s boot db-1",
			"1m0s request db-1 Run", "1m0s hook drain on db-1: OK",
			"1m0s request db-1 Run", "1m0s hook drain on db-1 (replayed): OK",
		}
		if !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
		if len(heard) != len(want) {
			t.Errorf("OnEvent heard %v", heard)
		}
		if got, want := c.Events(), []string{"hook quorum on db-1 for db-2: OK", "reboot db-1", "boot db-1", "hook drain on db-1: OK"}; !slices.Equal(got, want) {
			t.Errorf("events %q, want %q", got, want)
		}
		if got, want := c.Calls(), []string{"quorum on db-1 for db-2 (attempt 1): OK", "drain on db-1 (attempt 1): OK", "drain on db-1 (replayed): OK"}; !slices.Equal(got, want) {
			t.Errorf("calls %q, want %q", got, want)
		}
		if len(c.tables) != 1 {
			t.Errorf("%d hook tables parsed, want 1", len(c.tables))
		}
	})
}

// A reboot takes the node down for a boot time from the seed. Then the node comes up on its
// activated image, falls back to the previous one, or hangs. Each request reaches the node after a
// latency from the seed.
func TestBootTimeAndLatency(t *testing.T) {
	boot := simrand.Range{Min: 30 * time.Second, Max: 90 * time.Second}
	for _, tc := range []struct {
		name              string
		fallsBack, hangs  bool
		want              Kind
		running           byte
		active, reachable bool
	}{
		{name: "boot", want: KindBoot, running: 2, reachable: true},
		{name: "fallback", fallsBack: true, want: KindFallback, running: 1, reachable: true},
		{name: "hang", hangs: true, want: KindHang, running: 1, active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				c := New("lab", nil, nil, &Node{Name: "db-1", Running: []byte{1}, Staged: []byte{2}, Active: true, FallsBack: tc.fallsBack, BootHangs: tc.hangs})
				c.Seed, c.Boot, c.Latency = 7, boot, simrand.Range{Min: time.Millisecond, Max: 40 * time.Millisecond}
				ended := awaitEvent(c, tc.want)
				start := time.Now()
				ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
				status := func() (*nodev1.StatusResponse, error) {
					var st *nodev1.StatusResponse
					return st, c.Call(ctx, "db-1", func(conn *client.Conn) (err error) {
						st, err = conn.Status(ctx, &nodev1.StatusRequest{})
						return err
					})
				}
				if err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
					_, err := conn.Reboot(ctx, &nodev1.RebootRequest{})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := status(); !client.NotSent(err) {
					t.Errorf("a status while it reboots: %v, want it unsent", err)
				}
				if _, err := c.Dial(ctx, "db-1"); err == nil {
					t.Error("Dial reached the node while it reboots")
				}
				ended()
				st, err := status()
				if tc.reachable != (err == nil) {
					t.Fatalf("a status after the boot time: %v", err)
				}
				if err == nil && (st.Boot.Running.RootHash[0] != tc.running || st.Boot.BootId != "1") {
					t.Errorf("after the boot it runs %x in boot %s, want %x in boot 1", st.Boot.Running.RootHash, st.Boot.BootId, tc.running)
				}
				n := c.Nodes["db-1"]
				if n.Running[0] != tc.running || n.Active != tc.active {
					t.Errorf("it runs %x, active %v; want %x, active %v", n.Running, n.Active, tc.running, tc.active)
				}

				latency := c.Latency.Draw(7, "call/db-1/Reboot#1")
				up := latency + boot.Draw(7, "reboot/db-1#1/boot")
				var got []string
				for _, e := range c.History() {
					if e.Kind != KindRequest || e.Procedure == "Reboot" {
						got = append(got, fmt.Sprintf("%v %s", e.At.Sub(start), e))
					}
				}
				want := []string{
					fmt.Sprintf("%v request db-1 Reboot", latency), fmt.Sprintf("%v reboot db-1", latency),
					fmt.Sprintf("%v %s db-1", up, tc.want),
				}
				if !slices.Equal(got, want) {
					t.Errorf("history %q, want %q", got, want)
				}
			})
		})
	}
}

// Each executor has its own view of the cluster, and the events of its requests and changes carry
// its name. A crashed view reaches no node, not even on an earlier connection, while the view of
// another executor still does. A connection from before a reboot does not reach the node until it
// is up again.
func TestViewsAndCrash(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c := New("lab", nil, nil, &Node{Name: "db-1", Running: []byte{1}, Staged: []byte{2}, Active: true})
		c.Boot = simrand.Range{Min: time.Minute}
		alice, bob := c.View("alice"), c.View("bob")
		up := awaitEvent(c, KindBoot)
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		info := func(conn *client.Conn) error {
			_, err := conn.Info(ctx, &nodev1.InfoRequest{})
			return err
		}
		conn, err := alice.Dial(ctx, "db-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Reboot(ctx, &nodev1.RebootRequest{}); err != nil {
			t.Fatal(err)
		}
		if err := info(conn); !client.NotSent(err) {
			t.Errorf("Info on alice's connection while db-1 boots: %v, want it unsent", err)
		}
		up()
		if err := info(conn); err != nil {
			t.Errorf("Info on alice's connection once db-1 is up: %v", err)
		}

		alice.Crash()
		alice.Crash()
		if err := info(conn); !client.NotSent(err) {
			t.Errorf("Info on the connection alice dialled before she crashed: %v, want it unsent", err)
		}
		if err := alice.Call(ctx, "db-1", info); !client.NotSent(err) {
			t.Errorf("a call of crashed alice: %v, want it unsent", err)
		}
		if _, err := alice.Dial(ctx, "db-1"); !client.NotSent(err) {
			t.Errorf("Dial of crashed alice: %v, want it unsent", err)
		}
		if err := bob.Call(ctx, "db-1", info); err != nil {
			t.Errorf("bob's call after alice crashed: %v", err)
		}
		if !alice.Crashed() || bob.Crashed() || alice.Executor() != "alice" {
			t.Errorf("crashed: alice %v, bob %v", alice.Crashed(), bob.Crashed())
		}

		var got []string
		for _, e := range c.History() {
			got = append(got, e.Executor+": "+e.String())
		}
		want := []string{
			"alice: request db-1 Reboot", "alice: reboot db-1", ": boot db-1",
			"alice: request db-1 Info", "alice: crash alice", "bob: request db-1 Info",
		}
		if !slices.Equal(got, want) {
			t.Errorf("history %q, want %q", got, want)
		}
	})
}

// A request arrives at its node at one instant, under the lock that also protects a crash. If the
// executor crashes while the request is in transit, it never arrives. If the node took it before
// the crash, it still runs there.
func TestCrashAndRequestArrival(t *testing.T) {
	history := func(c *Cluster) []string {
		var got []string
		for _, e := range c.History() {
			got = append(got, e.Executor+": "+e.String())
		}
		return got
	}
	reboot := func(ctx context.Context, v *View) error {
		return v.Call(ctx, "db-1", func(conn *client.Conn) error {
			_, err := conn.Reboot(ctx, &nodev1.RebootRequest{})
			return err
		})
	}
	// A request in transit is dropped for an unnamed view as well as for a named one.
	for _, name := range []string{"alice", ""} {
		t.Run("in transit/"+cmp.Or(name, "unnamed"), func(t *testing.T) {
			testwait.Bubble(t, func(t *testing.T) {
				c := New("lab", nil, nil, &Node{Name: "db-1", Running: []byte{1}})
				c.Latency = simrand.Range{Min: time.Second}
				v := c.View(name)
				ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
				done := make(chan error)
				go func() { done <- reboot(ctx, v) }()
				// The request is on its way to db-1 and waits for its latency to pass.
				synctest.Wait()
				v.Crash()
				if err := <-done; connect.CodeOf(err) != connect.CodeUnavailable {
					t.Errorf("the reboot in transit = %v, want it unavailable", err)
				}
				if got := history(c); len(got) != 1 || !strings.HasSuffix(got[0], "crash "+name) {
					t.Errorf("history %q, want only the crash", got)
				}
			})
		})
	}
	t.Run("stream in transit", func(t *testing.T) {
		testwait.Bubble(t, func(t *testing.T) {
			c := New("lab", nil, nil, &Node{Name: "db-1", Running: []byte{1}})
			c.Latency = simrand.Range{Min: time.Second}
			alice := c.View("alice")
			ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
			done := make(chan error)
			go func() {
				done <- alice.Call(ctx, "db-1", func(conn *client.Conn) error {
					stream, err := conn.Upgrade(ctx)
					if err != nil {
						return err
					}
					if err := stream.Send(&nodev1.UpgradeRequest{Message: &nodev1.UpgradeRequest_Header{Header: &nodev1.UpgradeHeader{}}}); err != nil && !errors.Is(err, io.EOF) {
						return err
					}
					_, err = stream.CloseAndReceive()
					return err
				})
			}()
			// The upgrade's header is on its way to db-1 and waits for its latency to pass.
			synctest.Wait()
			alice.Crash()
			if err := <-done; connect.CodeOf(err) != connect.CodeUnavailable {
				t.Errorf("the upgrade in transit = %v, want it unavailable", err)
			}
			if got, want := history(c), []string{"alice: crash alice"}; !slices.Equal(got, want) {
				t.Errorf("history %q, want %q", got, want)
			}
		})
	})
	t.Run("accepted", func(t *testing.T) {
		testwait.Bubble(t, func(t *testing.T) {
			c := New("lab", nil, nil, &Node{Name: "db-1", Running: []byte{1}})
			c.Latency = simrand.Range{Min: time.Second}
			alice := c.View("alice")
			c.OnEvent = func(e Event) {
				if e.Kind == KindRequest {
					alice.CrashLocked()
				}
			}
			ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
			if err := reboot(ctx, alice); err != nil {
				t.Errorf("the reboot db-1 took before alice crashed: %v", err)
			}
			want := []string{"alice: request db-1 Reboot", "alice: crash alice", "alice: reboot db-1", ": boot db-1"}
			if got := history(c); !slices.Equal(got, want) {
				t.Errorf("history %q, want %q", got, want)
			}
		})
	})
}

// awaitEvent returns a function that waits for the cluster's first event of kind. Do not wait for
// the time of the event instead: a goroutine that wakes at that instant may run before the one that
// makes the event.
func awaitEvent(c *Cluster, kind Kind) (wait func()) {
	happened := make(chan struct{})
	c.OnEvent = func(e Event) {
		if e.Kind == kind {
			c.OnEvent = nil
			close(happened)
		}
	}
	return func() { <-happened }
}

// Cluster.Answer answers a call before the node's script. A node that is down for one executor is
// still reachable for another. Record adds a simulator's event, and OnEvent receives it. Booting is
// true while a boot is due.
func TestAnswerDownFromRecordAndBooting(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c := New("lab", nil, Table(t, "acmedb", ok("quorum")), &Node{Name: "db-1", Running: []byte{1}, Script: map[string][]string{"quorum": {"RETRY"}}})
		var calls []Call
		c.Answer = func(call Call) (string, bool) {
			calls = append(calls, call)
			return "DENIED LAGGING behind", call.Target == "db-2"
		}
		alice, bob := c.View("alice"), c.View("bob")
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 2})
		quorum := func(v *View, target string) (string, error) {
			var resp *hookv1.RunResponse
			err := v.Call(ctx, "db-1", func(conn *client.Conn) (err error) {
				resp, err = hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{Hook: "quorum", Target: target, Attempt: 3})
				return err
			})
			return resp.GetResult().String(), err
		}
		if got, err := quorum(alice, "db-2"); err != nil || got != "RESULT_DENIED" {
			t.Errorf("quorum for db-2: %s, %v; want Answer's DENIED", got, err)
		}
		if got, err := quorum(alice, "db-3"); err != nil || got != "RESULT_RETRY" {
			t.Errorf("quorum for db-3: %s, %v; want the script's RETRY", got, err)
		}
		if want := (Call{Node: "db-1", Hook: "quorum", Target: "db-2", Executor: "alice", Attempt: 3, Args: map[string]any{}}); len(calls) != 2 || !reflect.DeepEqual(calls[0], want) {
			t.Errorf("Answer heard %+v, want %+v first", calls, want)
		}

		unlock := c.Lock()
		c.Nodes["db-1"].DownFrom = map[string]bool{"alice": true}
		unlock()
		if _, err := quorum(alice, "db-3"); !client.NotSent(err) {
			t.Errorf("alice's call while db-1 is down from her: %v", err)
		}
		if _, err := quorum(bob, "db-3"); err != nil {
			t.Errorf("bob's call while db-1 is down from alice: %v", err)
		}

		var heard []string
		c.OnEvent = func(e Event) {
			heard = append(heard, e.String())
			if e.Kind == "run" {
				c.RecordLocked(Event{Kind: "wave", Run: e.Run, Detail: "1"})
			}
		}
		c.Record(Event{Kind: "run", Run: "upgrade", Detail: "paused"})
		if want := []string{"run upgrade paused", "wave upgrade 1"}; !slices.Equal(heard, want) {
			t.Errorf("OnEvent heard %q, want %q", heard, want)
		}

		c.OnEvent = nil
		c.Boot = simrand.Range{Min: time.Minute}
		if err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			_, err := conn.Reboot(ctx, &nodev1.RebootRequest{})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !c.Booting() {
			t.Error("not booting after a reboot")
		}
		time.Sleep(2 * time.Minute)
		if c.Booting() {
			t.Error("booting once the boot time ran out")
		}
	})
}

// A node's status reports the materials it was given. A delivery of materials replaces them. The
// status describes them without their secret bytes.
func TestFakeMaterials(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		c := New("lab", []byte(`{"apiVersion":"orchestration.chalkos.dev/v1alpha1","flavor":"acmedb"}`), Table(t, "acmedb"),
			&Node{Name: "db-1", Running: []byte{1}, Materials: &nodev1.MaterialsStatus{Cluster: "lab", StoreVersion: 1, Materials: []*nodev1.MaterialDigest{{Name: "old", Type: "random"}}}})
		ctx := client.WithFence(t.Context(), client.Fence{Cluster: "lab", Generation: 1})
		status := func() *nodev1.MaterialsStatus {
			var st *nodev1.StatusResponse
			if err := c.Call(ctx, "db-1", func(conn *client.Conn) (err error) {
				st, err = conn.Status(ctx, &nodev1.StatusRequest{})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return st.GetMaterials()
		}
		if st := status(); st.GetStoreVersion() != 1 || len(st.GetMaterials()) != 1 || st.GetMaterials()[0].GetName() != "old" {
			t.Errorf("the scripted materials: %v", st)
		}
		cut := &nodev1.Materials{Cluster: "lab", StoreVersion: 2, Materials: []*nodev1.Material{
			{Name: "token", Type: "random", Current: []byte("secret")},
			{Name: "encryptionKey", Type: "named-symmetric-key", Current: []byte("0123456789abcdef"), CurrentName: "k-2", Accepted: [][]byte{[]byte(`{"name":"k-1","key":"MDEy"}`)}},
		}}
		if err := c.Call(ctx, "db-1", func(conn *client.Conn) error {
			_, err := conn.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Materials: cut})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		st := status()
		if st.GetStoreVersion() != 2 || len(st.GetMaterials()) != 2 {
			t.Fatalf("after the delivery: %v", st)
		}
		enc, token := st.GetMaterials()[0], st.GetMaterials()[1]
		if enc.GetName() != "encryptionKey" || enc.GetKeyName() != "k-2" || enc.GetAccepted() != 1 || token.GetName() != "token" || token.GetType() != "random" || token.GetDigest() == "" {
			t.Errorf("after the delivery: %v", st)
		}
		if bytes.Contains([]byte(st.String()), []byte("secret")) {
			t.Errorf("the status holds the secret: %v", st)
		}
	})
}
