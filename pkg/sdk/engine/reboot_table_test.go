package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// rebootEnv is what a case of the reboot step's table changes before the run: the lab, its node
// w1, the run's stop, its store and nodes, and its request.
type rebootEnv struct {
	l      *lab
	w1     *fakeNode
	cancel context.CancelFunc
	store  Store
	nodes  flavor.Nodes
	req    *Request
}

// The reboot step's transitions as an upgrade of w1 until reboot meets them: at each point the
// step can fail or stop, whether the node is released (its uncordon runs), whether the run undoes
// the image's activation, and where the record leaves the node. A node stays held when the run
// cannot tell that no reboot it does not hold boots the image, or when the node's boot is the one
// an operator must look at; a stop releases it when nothing it sent can boot the image.
func TestRebootStepTransitions(t *testing.T) {
	drain, hold2, uncordon := "drain w1 via cp1", "hold2 w1", "uncordon w1 via cp1"
	for _, c := range []struct {
		name  string
		setup func(env *rebootEnv)
		// hooks are the policy's hooks that ran; deactivated how often the activation was undone.
		hooks       []string
		deactivated int
		// state, step and held are the node's record at the end, and err what the error says.
		state NodeState
		step  string
		held  bool
		err   string
	}{
		{
			name:  "released",
			setup: func(*rebootEnv) {},
			hooks: []string{drain, uncordon}, state: Done,
		},
		{
			name: "gate stops before any action",
			setup: func(env *rebootEnv) {
				env.l.gate = func(context.Context, Exec, string) error {
					env.cancel()
					return nil
				}
			},
			hooks: nil, state: Staged, step: "ensure-staged", err: "context canceled",
		},
		{
			name: "action fails",
			setup: func(env *rebootEnv) {
				env.l.hold2 = func(context.Context, string) error { return errors.New("the pod disruption budget refuses") }
			},
			hooks: []string{drain, hold2, uncordon}, state: NodeFailed, step: "hold", err: "the pod disruption budget refuses",
		},
		{
			name: "stop during the hold",
			setup: func(env *rebootEnv) {
				env.l.hold2 = func(ctx context.Context, _ string) error {
					env.cancel()
					return ctx.Err()
				}
			},
			hooks: []string{drain, hold2, uncordon}, state: Holding, step: "hold", err: "context canceled",
		},
		{
			name: "status under the hold fails",
			setup: func(env *rebootEnv) {
				failed := false
				env.w1.onStatus = func(bool) error {
					if !failed && slices.Contains(env.l.taken(), drain) {
						failed = true
						return connect.NewError(connect.CodeUnavailable, "the status was lost")
					}
					return nil
				}
			},
			hooks: []string{drain}, state: NodeFailed, step: "hold", held: true, err: "the status was lost; it stays drained",
		},
		{
			name: "boot unknown under the hold",
			setup: func(env *rebootEnv) {
				env.w1.onStatus = func(bool) error {
					if slices.Contains(env.l.taken(), drain) {
						env.w1.bootError = "the boot loader's entries cannot be read"
					}
					return nil
				}
			},
			hooks: []string{drain}, state: NodeFailed, step: "hold", held: true, err: "its boot is unknown: the boot loader's entries cannot be read; it stays drained",
		},
		{
			name:  "activation fails, not next",
			setup: func(env *rebootEnv) { env.w1.activateFails = true },
			hooks: []string{drain, uncordon}, state: NodeFailed, step: "ensure-activated", err: "renaming the entry failed",
		},
		{
			name:  "activation fails, boot unknown",
			setup: func(env *rebootEnv) { env.w1.activateFails, env.w1.loseBoot = true, true },
			hooks: []string{drain}, state: NodeFailed, step: "ensure-activated", held: true, err: "it stays drained, as its status, which tells whether next boots next, cannot be read",
		},
		{
			name:  "activation fails, booted",
			setup: func(env *rebootEnv) { env.w1.activateFails, env.w1.bootsOnFailure = true, true },
			hooks: []string{drain}, state: NodeFailed, step: "ensure-activated", held: true, err: "w1 runs next already, so it stays drained",
		},
		{
			name: "stop once the reboot is dispatched",
			setup: func(env *rebootEnv) {
				env.store = &stopAtStore{node: "w1", step: "ensure-rebooted", cancel: env.cancel}
			},
			hooks: []string{drain, uncordon}, deactivated: 1, state: Staged, step: "ensure-staged", err: "context canceled",
		},
		{
			name: "stop keeps the reboot unsent",
			setup: func(env *rebootEnv) {
				u := &unsentReboot{c: env.l, node: "w1", cancel: env.cancel}
				env.store, env.nodes = u, u
			},
			hooks: []string{drain, uncordon}, deactivated: 1, state: Staged, step: "ensure-staged", err: "context canceled",
		},
		{
			name:  "reboot fails",
			setup: func(env *rebootEnv) { env.w1.rebootFails = true },
			hooks: []string{drain}, state: NodeFailed, step: "ensure-rebooted", held: true, err: "systemd refused the reboot; it stays drained",
		},
		{
			name: "stop during the wait",
			setup: func(env *rebootEnv) {
				env.l.ready = func(context.Context, Exec, string) error {
					env.cancel()
					return errors.New("it does not serve yet")
				}
			},
			hooks: []string{drain, uncordon}, state: Rebooting, step: "ensure-booted", err: "it does not serve yet",
		},
		{
			name: "wait times out",
			setup: func(env *rebootEnv) {
				env.req.Timeout = 300 * time.Millisecond
				env.l.ready = func(context.Context, Exec, string) error { return errors.New("it does not serve yet") }
			},
			hooks: []string{drain}, state: NodeFailed, step: "ensure-booted", held: true, err: "it does not serve yet; it stays drained",
		},
		{
			name:  "falls back",
			setup: func(env *rebootEnv) { env.w1.fallBack = true },
			hooks: []string{drain}, state: FellBack, step: "ensure-booted", held: true, err: "failed: rolled back to 010101010101; it stays drained",
		},
		{
			name:  "boot settles unhealthy",
			setup: func(env *rebootEnv) { env.w1.unhealthy = true },
			hooks: []string{drain}, state: NodeFailed, step: "ensure-booted", held: true, err: "settled and is not healthy: kubelet not running; it stays drained",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLab(t, "cp1", "w1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := l.upgradeRequest(UntilReboot, "w1")
			env := &rebootEnv{l: l, w1: l.nodes["w1"], cancel: cancel, store: &MemoryStore{}, req: &req}
			c.setup(env)
			var out lines
			e := l.engineOf(&out)
			if env.nodes != nil {
				e.Nodes = env.nodes
			}
			_, err := l.run(ctx, e, env.store, req)
			switch {
			case c.err == "" && err != nil:
				t.Errorf("err = %v", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("err = %v, want one that says %q", err, c.err)
			}
			if got := l.taken(); !slices.Equal(got, c.hooks) {
				t.Errorf("hooks %q, want %q", got, c.hooks)
			}
			if got := env.w1.called("DeactivateImage"); got != c.deactivated {
				t.Errorf("deactivated %d times, want %d", got, c.deactivated)
			}
			rec, _, _ := env.store.Load(context.Background())
			if nr := rec.Plan[0].Nodes["w1"]; nr.State != c.state || nr.Step != c.step || nr.Held != c.held {
				t.Errorf("w1's record %s %s held %v, want %s %s held %v\n%s", nr.State, nr.Step, nr.Held, c.state, c.step, c.held, &out)
			}
		})
	}
}
