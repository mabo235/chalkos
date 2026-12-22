package engine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// RolloutTrial is the trial of a coordinator's config in an ordered delivery, unless the run sets
// its own. It must be long enough for the coordinator's components to pull their images and start,
// because the delivered gates wait for them.
const RolloutTrial = 10 * time.Minute

// DefaultTimeout is used when Request.Timeout is zero.
const DefaultTimeout = 30 * time.Minute

// ErrNotHandedOver is returned by HandOver when nothing took over the node.
var ErrNotHandedOver = errors.New("the node was not handed over")

// Request describes what a run changes and how.
type Request struct {
	Kind Kind
	// Nodes are the nodes the run changes. For an upgrade, they are the nodes the front end chose,
	// each with its image. For a rollback, they are the named nodes, or every node of All if none
	// is named. A reboot or a disruption has one. A delivery has the named nodes, in order.
	Nodes []string
	// Named are the nodes given on the command line, or empty for every node. Image is the image
	// given there. The record keeps both for a resume.
	Named []string
	Image string
	// All are all nodes of the cluster, from the cluster files. Without cluster files, they are the
	// nodes the front end reaches.
	All []string
	// Observed holds what the front end has already read of nodes with Observe. Plan reads the
	// others.
	Observed map[string]Observation
	// Images maps each node to the image an upgrade stages on it.
	Images map[string]Image
	// Until is how far the run takes its nodes. Zero stands for UntilReboot, or UntilConfirm for a
	// delivery.
	Until Until
	// MaxUnavailable is how many nodes may change at once. It does not apply to coordinators.
	MaxUnavailable int
	// Recover uses only the core API of the named nodes, without constraints, holds or roles.
	Recover bool
	// RetryFailed installs an image once more on nodes that fell back from it.
	RetryFailed bool
	// RecoverFirst names a node still held by an earlier upgrade. The
	// replacement must reboot it first, without crossing a stage boundary.
	// Supply the same name when resuming the replacement.
	RecoverFirst string
	// NoHold reboots without the policies' holds, like node reboot --no-drain.
	NoHold bool
	// HandOver is for a disruption. It is called once the node is held, lets the infrastructure
	// interrupt the node, and returns when the interruption is over. After a resume it may be
	// called again for the same node. It must then wait for the same interruption, or return at
	// once if that is over.
	//
	// It returns ErrNotHandedOver if nothing interrupted the node, for example because the request
	// was withdrawn before approval. The node is then released at once, without waiting for its
	// boot. This is unrelated to the Record's Handover between a cluster's runs.
	HandOver func(ctx context.Context, node string) error
	// Try is the length of a delivery's trial. 0 applies the config for good, except that an
	// ordered coordinator gets RolloutTrial.
	Try time.Duration
	// NoConfirm leaves a delivery's trial unconfirmed.
	NoConfirm bool
	// Timeout limits each wait for a node and each policy action, such as a drain. 0 stands for
	// DefaultTimeout.
	Timeout time.Duration
	Options Options
	// Set holds values for the flags of orchestration descriptors, by flavor and flag, as given
	// with --set: {"acmedb": {"maxLag": "5"}}. Plan refuses a flag that the flavor's descriptor
	// does not declare.
	Set Options
	// AllowDisruption, set by --allow-disruption, lets a gate pass that reports a loss of
	// availability. The gate's reason is recorded in the trail.
	AllowDisruption bool
	// AllowDegraded, set by --allow-degraded, is the reason for starting the run on a cluster whose
	// health is not OK. The record keeps it. If empty, the run does not start on such a cluster.
	AllowDegraded string
	// MaxPause limits each pause for the cluster's health. After that the run stops as Paused. 0
	// stands for DefaultMaxPause.
	MaxPause time.Duration
	// Resume is the unfinished run to continue. Call Engine.Resume in place of Start. Plan then
	// reads the version of the config that each node of a delivery gets. It does not touch a trial
	// that the run left open, because Resume settles it.
	Resume *Record
	// RefuseOrdered, if set, is the error Plan returns for a delivery that must be ordered. An
	// ordered delivery uses trials, and a delivery with payloads cannot be put on trial.
	RefuseOrdered error
	// Command is the command line, for the record.
	Command string
	// Flags lists the front end's flags whose values the record does not keep, for example
	// "--ignore-unit". A resume cannot set them again.
	Flags []string
}

// Image is an image that an upgrade stages. It is either chalkctl's disk image or a reference that
// the node pulls.
type Image interface {
	// Name is the image's name in messages.
	Name() string
	// Header describes the image to the node, including its root hash.
	Header() *nodev1.ImageHeader
	// Source is where the node gets the image from. It is nil if the engine streams it.
	Source() *nodev1.ImageSource
	// Size is the number of bytes that Stream returns.
	Size() uint64
	// Stream opens the image's parts, and done closes them. It is only called for an image without
	// a Source.
	Stream() (r io.Reader, done func(), err error)
	// Facts returns the image's flavor-facts.json, which constraints check, or nil if it has none.
	Facts() []byte
	// Bundle returns the image's orchestration descriptor and hook table, or nil if it has neither.
	Bundle() (*orchestration.Bundle, error)
	// Origin says where the front end read the image, for the record. It is an image directory, a
	// raw image or a registry reference.
	Origin() string
}

// Refresher is a FrontEnd that can request a delivery for a node that already runs the config, for
// example because the node lacks the materials that the delivery carries.
type Refresher interface {
	// Refresh reports whether the node behind conn gets a delivery although it already runs the
	// config.
	Refresh(ctx context.Context, conn *client.Conn, node string) (bool, error)
}

// FrontEnd is what the engine calls while it runs a node's steps.
type FrontEnd interface {
	// BeforeStage is called on the node's connection before ensure-staged sends the image. chalkctl
	// prints what the config from Engine.Delivery changes. If the node refuses to show its config,
	// it calls Engine.Withhold, which withholds config from this node and every later one.
	BeforeStage(ctx context.Context, conn *client.Conn, node string) error
	// Progress returns a callback that receives how much of the image's total bytes was sent to
	// node. It may return nil.
	Progress(node string, total uint64) func(sent uint64)
	// Version returns the version of the config that a delivery gives the node behind conn. A
	// delivery to several nodes compares it with the version the node runs.
	Version(ctx context.Context, conn *client.Conn, node string) (string, error)
	// Delivery builds the request that delivers the node its config. try is the trial that the
	// engine sends with it. The front end also prints here what it shows before a delivery.
	Delivery(ctx context.Context, conn *client.Conn, node string, try time.Duration) (*nodev1.ApplyConfigRequest, DeliveredConfig, error)
	// Applied receives the answer to a successful delivery. chalkctl prints it.
	Applied(node string, resp *nodev1.ApplyConfigResponse)
	// Finish ends the node's delivery. err is nil if it succeeded. Finish returns the error that
	// the delivery ends with.
	Finish(ctx context.Context, node string, err error) error
}

// DeliveredConfig says what a FrontEnd's Delivery delivers: the config's version, and the version
// the node ran before.
type DeliveredConfig struct {
	Version, Running string
}

// Observation is what a run reads from a node before it changes it.
type Observation struct {
	Info   *nodev1.InfoResponse
	Status *nodev1.StatusResponse
	// Role is the node's role as observed by its flavor's flavor.Roles. Roled is set when the
	// flavor has a Policy, which holds the node through its phases.
	Role  flavor.Role
	Roled bool
	// Bundle is the running image's orchestration descriptor and hook table, and Image its flavor
	// facts as JSON. Each is nil if the image has none.
	Bundle *orchestration.Bundle
	Image  map[string]any
	// Config is the config the node runs. It is only read together with the roles, and only if the
	// flavor's descriptor uses it. Facts is the answer of the descriptor's facts hook, or nil if
	// there is none. inputs is the digest of the bundle whose descriptor they were read for.
	Config *config.Redacted
	Facts  map[string]any
	inputs string
	// contract is set once the running image's contract is known, from this read or an earlier one.
	contract bool
}

// Engine runs one rollout. Call Plan, then Start, then Run, each once.
type Engine struct {
	// Nodes reaches the cluster's nodes. Its Cluster is the cluster that the run changes.
	Nodes flavor.Nodes
	// Flavors are the flavors the run knows. Those with a Policy hold and order their nodes. Their
	// flavor.Roles read the nodes' roles.
	Flavors flavor.Set
	// Store keeps the run record. If nil, it is kept in memory.
	Store Store
	// Lease is checked before every side effect. If nil, FileLease is used.
	Lease Lease
	// Executor identifies the run on the nodes, for example "chalkctl/alice@x1".
	Executor string
	// RequireAllFences requires a confirmed fence on every node before
	// starting or resuming, including nodes with no changes to apply.
	RequireAllFences bool
	// RequireCurrentFence refuses to take over from a writer ahead of the store.
	RequireCurrentFence bool
	// Say prints a progress line and Warn a warning. The engine serialises the calls and makes none
	// while it holds the lock on the record.
	Say, Warn func(format string, args ...any)
	FrontEnd  FrontEnd
	// Dial opens a new connection to node. Confirming a trial needs one, and deliveries use it.
	Dial func(ctx context.Context, node string) (*client.Conn, error)
	// VerifyTrial optionally checks a trial after the flavor's delivered gates
	// and before dispatching its confirmation. It may read the node but must
	// not change it. A failure is retried up to the trial deadline unless it
	// is a poll.Permanent. Supply the same check when resuming an open trial.
	VerifyTrial func(ctx context.Context, conn *client.Conn, node string) error
	// Renewer issues the node certificates that the run renews after a node's other steps. If nil,
	// the run renews none, for example because the cluster's flavor does.
	Renewer Renewer
	// TrustGeneration is the trust generation of the secrets file the run delivers from, and
	// Secrets the file's name. Start and Resume refuse to run while a node has a newer generation;
	// see TakeRequest. Zero, as with a client file, checks nothing.
	TrustGeneration uint64
	Secrets         string
	// Trust is the secrets file's trust bundle. Start and Resume give it to nodes that report an
	// older generation; see TakeRequest. If nil, no node gets one.
	Trust *nodev1.TrustBundle
	// These durations have defaults:
	//
	//   - Poll (3s) is the time between two checks of a node.
	//   - Grace (1m) is how long a settled boot may stay unhealthy before the wait for it ends.
	//   - GateWait (1m, at most Request.Timeout) is how long gates are retried.
	//   - TrialEnd (2m) is how far past a trial's deadline its confirmation and the wait for its
	//     end may run.
	Poll, Grace, GateWait, TrialEnd time.Duration

	req      Request
	policies map[string]Policy
	selected map[string]PolicySelection
	// flagsOf is the run whose descriptor flags are used by a confirmation without a plan; see
	// ConfirmFlags.
	flagsOf string
	nodes   map[string]*node
	// coordinators are the cluster's nodes that act on behalf of the others.
	coordinators []string
	// ordered are the flavors whose constraints a delivery changes.
	ordered map[string]bool
	// descriptorWaves are the waves of the run's nodes whose flavor has a descriptor.
	descriptorWaves [][]string
	// rollbackTo has the images that a rollback boots.
	rollbackTo rollback
	withheld   atomic.Bool
	// withholdOnce limits the front end's message about withheld config to one.
	withholdOnce sync.Once
	// cancel ends the run's context once a node refused the run because of a newer fence.
	cancel context.CancelCauseFunc
	// fenced is a context that ends once a node refused the run because of a newer fence. fence
	// ends it, and fenceOnce creates it. It also ends the completion steps that continue after a
	// stop.
	fenceOnce sync.Once
	fenced    context.Context
	fence     context.CancelCauseFunc

	// seen is what the run last read of the cluster's nodes. It is refreshed before each wave, and
	// the descriptors' variables are built from it. bundles are the compiled descriptors by digest.
	// seenMu guards both.
	seenMu  sync.Mutex
	seen    map[string]Observation
	bundles map[string]*orchestration.Compiled

	mu      sync.Mutex
	rec     *Record
	version string
	// at is the index of the current stage in the record's plan, wave is the index of its next
	// wave, and ran counts the waves the run has run. planners holds, for each stage, the
	// descriptor policy whose plan hook returned it. It is nil for a stage of the run's own kind or
	// for the rest.
	at, wave, ran int
	planners      []*descriptorPolicy
	// firsts are the nodes that go first according to the run's plan. A stage that does not come
	// from a plan hook keeps them.
	firsts map[string]bool

	// healths are the cluster healths of the run's flavors, which the run watches. degradedStart is
	// the AllowDegraded reason if the run started on a cluster whose health was not OK.
	healths       []*health
	degradedStart string
	// settledOnce is set once the run has settled before the first node it changes, and settleErr
	// is the result. settleMu makes the other nodes of a delivery's wave wait for that settle.
	settleMu    sync.Mutex
	settledOnce bool
	settleErr   error
	// pauseMu lets only one node pause the run at a time. pausedOut is the error of a pause that
	// reached MaxPause or was ended by a stop request. It stops every node at its next safe point.
	// stopRequested is closed once the Stopper in Run's context asks the run to stop.
	pauseMu       sync.Mutex
	pausedOut     error
	stopRequested <-chan struct{}

	// out serialises Say, Warn and the trail. trailOnce limits the warning about a failing trail to
	// one.
	out       sync.Mutex
	trailOnce sync.Once
}

func (e *Engine) poll() time.Duration     { return cmp.Or(e.Poll, 3*time.Second) }
func (e *Engine) grace() time.Duration    { return cmp.Or(e.Grace, time.Minute) }
func (e *Engine) trialEnd() time.Duration { return cmp.Or(e.TrialEnd, 2*time.Minute) }

// timeout is the request's Timeout, or DefaultTimeout.
func (e *Engine) timeout() time.Duration { return cmp.Or(e.req.Timeout, DefaultTimeout) }

func (e *Engine) gateWait() time.Duration { return min(cmp.Or(e.GateWait, time.Minute), e.timeout()) }

func (e *Engine) store() Store {
	if e.Store == nil {
		e.Store = &MemoryStore{}
	}
	return e.Store
}

func (e *Engine) lease() Lease {
	if e.Lease == nil {
		return FileLease{}
	}
	return e.Lease
}

// trailTimeout limits each append to the trail, so that a store that does not answer cannot hold up
// the run.
const trailTimeout = 10 * time.Second

// say prints a progress line and adds it to the trail. Any node's goroutine may call it. If the
// trail cannot be written, say warns once and the run continues without it.
func (e *Engine) say(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	e.mu.Lock()
	trail := e.rec != nil
	if trail {
		e.rec.Trail.Last = line
		e.rec.Trail.Entries++
	}
	e.mu.Unlock()
	e.out.Lock()
	defer e.out.Unlock()
	if e.Say != nil {
		e.Say("%s", line)
	}
	if !trail {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), trailTimeout)
	defer cancel()
	if err := e.store().Trail(ctx, TrailEntry{Time: time.Now().UTC(), Line: line}); err != nil && e.Warn != nil {
		e.trailOnce.Do(func() { e.Warn("the run's trail: %v", err) })
	}
}

// warn prints a warning.
func (e *Engine) warn(format string, args ...any) {
	e.out.Lock()
	defer e.out.Unlock()
	if e.Warn != nil {
		e.Warn(format, args...)
	}
}

// node is a node of a run.
type node struct {
	name string
	// flavor and platform are those of the image it runs, from its Info.
	flavor, platform string
	// policy is the policy of its flavor. It is nil if the flavor has none, and the node then has
	// no role.
	policy Policy
	role   flavor.Role
	// image is what an upgrade stages on the node. delivery is the config it gets with the image,
	// or nil if the run withholds config. secret is the fallback secret for new volumes in that
	// config.
	image    Image
	delivery *sdk.Delivery
	secret   string
	// uncounted is set once a rollback staged its image without boot tries. held is set once the
	// policy holds the node before its reboot.
	uncounted, held bool
	// status is the node's status as read by the plan.
	status *nodev1.StatusResponse
	// rebooted is the boot that a resume waits for, if the interrupted run already sent the reboot
	// and the node took or answered it. It is nil otherwise.
	rebooted *bootTarget
	// handedOver is set just before a disruption calls HandOver for the node. From then on, a stop
	// keeps the node held.
	handedOver bool
	// version is the config that a delivery gives the node, and runs is the config it runs.
	version, runs string
	// refresh is set if a Refresher asks for a delivery although the node already runs the config.
	refresh bool
	// first is set if an order entry with maxParallel 1 takes the node, in a flavor with a
	// descriptor. A delivery holds such a node, puts its config on trial and confirms it before the
	// next node.
	first bool
}

// coordinator reports whether the node acts on behalf of the others in its flavor's cluster.
func (n *node) coordinator() bool { return n.policy != nil && n.role.Coordinator }

// member reports whether the node serves its flavor's cluster.
func (n *node) member() bool { return n.policy != nil && n.role.Member }

// heldNote says that the node stays held after an error, in the flavor's own words, for example "it
// stays cordoned". If the flavor gives none, the note says that the node is held by its flavor.
func (n *node) heldNote() string {
	if n.policy == nil || n.role.Held == "" {
		return "it stays held by its flavor"
	}
	return "it stays " + n.role.Held
}

// stillHeld adds to err that the node stays held, if its flavor holds it, and that running the
// command again waits for it and releases it.
func (n *node) stillHeld(err error) error {
	if n.held && n.member() {
		return fmt.Errorf("%w; %s; run the command again to wait for it and release it", err, n.heldNote())
	}
	return err
}

// orchestrated reports whether the flavor called name has a Policy.
func (e *Engine) orchestrated(name string) bool {
	for _, f := range e.Flavors {
		if f.Name() == name {
			_, ok := f.(Orchestrated)
			return ok
		}
	}
	return false
}

// buildPolicies builds the policies of the run's flavors with its options.
func (e *Engine) buildPolicies() {
	e.policies = map[string]Policy{}
	for _, o := range flavor.Hooks[Orchestrated](e.Flavors) {
		name := o.(flavor.Flavor).Name()
		e.policies[name] = o.Policy(PolicyParams{Options: e.req.Options[name], Timeout: e.timeout(), GateWait: e.gateWait(), AllowDisruption: e.req.AllowDisruption})
	}
}

// Observe reads what a node runs and its status. With roles, it also reads its image's
// orchestration bundle and its role in its flavor's cluster. If the flavor has a descriptor,
// Observe also reads the config that descriptor needs and calls its facts hook. The descriptor is
// the one the run follows, or else the one the node runs. Without roles, as for a recovery, it uses
// only the core API.
func (e *Engine) Observe(ctx context.Context, name string, roles bool) (Observation, error) {
	var o Observation
	err := e.Nodes.Call(ctx, name, func(conn *client.Conn) error {
		info, err := conn.Info(ctx, &nodev1.InfoRequest{})
		if err != nil {
			return err
		}
		st, err := conn.Status(ctx, &nodev1.StatusRequest{})
		if err != nil {
			return err
		}
		o.Info, o.Status = info, st
		// A plain image has no orchestration.
		if info.GetFlavor() == "" || !roles {
			return nil
		}
		// The contract belongs to the image. If the node still runs the same image as at the last
		// read, do not ask for it again.
		if prev, ok := e.seenAs(name); ok && sameImage(prev, o) {
			o.Bundle, o.Image = prev.Bundle, prev.Image
		} else if o.Bundle, o.Image, err = e.contractOf(ctx, conn, false); err != nil {
			return err
		}
		o.contract = true
		if b := e.inputsOf(info.GetFlavor(), o.Bundle); b != nil {
			c, err := e.compiled(b)
			if err != nil {
				return err
			}
			// Reading a node's config needs the admin role, so do it only if the descriptor uses
			// the config. In a partial cluster this includes the desired documents, because the
			// running ones stand in for them there.
			if c.ReadsConfig || c.ReadsDesiredConfig && e.Nodes.Cluster().Partial() {
				running, err := sdk.SlotConfig(ctx, conn, false)
				if err != nil {
					return err
				}
				o.Config = &running
			}
			if o.Facts, err = e.factsOf(ctx, conn, name, b); err != nil {
				return err
			}
			o.inputs = b.Digest
		}
		o.Role, o.Roled, err = e.readRole(ctx, conn, info.GetFlavor())
		return err
	})
	if err == nil && roles {
		e.see(name, o)
	}
	return o, err
}

// sameImage reports whether the node still runs the image and flavor it ran when prev was read. It
// is false if prev has no contract, because then there is nothing to reuse.
func sameImage(prev, o Observation) bool {
	root := o.Status.GetBoot().GetRunning().GetRootHash()
	return prev.contract && len(root) > 0 && bytes.Equal(root, prev.Status.GetBoot().GetRunning().GetRootHash()) &&
		prev.Info.GetFlavor() == o.Info.GetFlavor()
}

// readRole reads the node's role in the cluster of the flavor called name, using its flavor.Roles.
// The bool is false if the flavor has no Policy. A flavor with a Policy but without Roles gives the
// zero Role.
func (e *Engine) readRole(ctx context.Context, conn *client.Conn, name string) (flavor.Role, bool, error) {
	if !e.orchestrated(name) {
		return flavor.Role{}, false, nil
	}
	for _, f := range e.Flavors {
		if r, ok := f.(flavor.Roles); ok && f.Name() == name {
			role, err := r.ObservedRole(ctx, conn)
			return role, true, err
		}
	}
	return flavor.Role{}, true, nil
}

// Withhold stops the run from giving nodes config and fallback secrets from now on, and prints the
// line once. It is used, for example, for credentials below the admin role, which may not deliver
// config with an image.
func (e *Engine) Withhold(format string, args ...any) {
	e.withholdOnce.Do(func() {
		e.withheld.Store(true)
		e.say(format, args...)
	})
}

// Withheld reports whether the run withholds config.
func (e *Engine) Withheld() bool { return e.withheld.Load() }

// SetDelivery sets the config that node gets with its image, and the fallback secret for its new
// encrypted volumes. It returns an error for a node the run does not change.
func (e *Engine) SetDelivery(node string, d *sdk.Delivery, secret string) error {
	n, ok := e.nodes[node]
	if !ok {
		return fmt.Errorf("the run does not change %s", node)
	}
	n.delivery, n.secret = d, secret
	return nil
}

// Delivery returns the config that node gets with its image, or nil while the run withholds config.
func (e *Engine) Delivery(node string) *sdk.Delivery {
	if n := e.nodes[node]; n != nil && !e.withheld.Load() {
		return n.delivery
	}
	return nil
}

// RollbackTo names the image that a rollback boots, or the image of each architecture.
func (e *Engine) RollbackTo() string { return e.rollbackTo.String() }

// Coordinators returns the cluster's nodes that act on behalf of the others.
func (e *Engine) Coordinators() []string { return slices.Clone(e.coordinators) }

// Ordered reports whether a delivery must go in order. This is the case if it changes something
// that a constraint limits, or if a descriptor's order makes a node go first.
func (e *Engine) Ordered() bool {
	if len(e.ordered) > 0 {
		return true
	}
	for _, n := range e.nodes {
		if n.first {
			return true
		}
	}
	return false
}

// goesFirst reports whether the node goes first, one at a time. That applies to coordinators. In a
// delivery, it applies only to coordinators of a flavor that the delivery orders, and to nodes
// taken by an order entry with maxParallel 1.
func (e *Engine) goesFirst(n *node) bool {
	if _, ok := n.policy.(*descriptorPolicy); ok && e.req.Kind == KindDeliver {
		return n.first
	}
	if e.req.Kind == KindDeliver {
		return n.coordinator() && e.ordered[n.flavor]
	}
	return n.coordinator()
}

// Order returns the run's nodes in the order the run takes them.
func (e *Engine) Order() []string { return slices.Concat(e.waves()...) }

// waves returns the run's waves, as computed by planWaves from its nodes.
func (e *Engine) waves() [][]string {
	w := waveInputs{kind: e.req.Kind, named: e.req.Nodes, maxUnavailable: e.req.MaxUnavailable, descriptorWaves: e.descriptorWaves, ordered: len(e.ordered) > 0, first: map[string]bool{}}
	for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
		if _, ok := e.nodes[name].policy.(*descriptorPolicy); !ok {
			w.rest = append(w.rest, name)
			w.first[name] = e.goesFirst(e.nodes[name])
		}
	}
	return planWaves(w)
}

// planWaves orders the run's nodes whose flavor has a descriptor. It goes flavor by flavor and
// follows each descriptor's order.
func (e *Engine) planWaves() error {
	e.descriptorWaves = nil
	ds := e.descriptors()
	for _, fl := range slices.Sorted(maps.Keys(ds)) {
		// Drop the cached variables. They were built before the plan assigned the images.
		ds[fl].forget()
		var names []string
		for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
			if e.nodes[name].policy == Policy(ds[fl]) {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			continue
		}
		// If the order has no entries, a delivery works as for a flavor without a descriptor: one
		// node at a time, in the order the nodes were named.
		if e.req.Kind == KindDeliver && len(ds[fl].d.Order) == 0 {
			for _, name := range e.req.Nodes {
				if slices.Contains(names, name) {
					e.descriptorWaves = append(e.descriptorWaves, []string{name})
				}
			}
			continue
		}
		waves, first, err := ds[fl].waves(names)
		if err != nil {
			return err
		}
		for name, f := range first {
			e.nodes[name].first = f
		}
		// A delivery until deliver leaves one trial open, so its nodes must go one at a time.
		if e.req.Kind == KindDeliver && e.req.Until == UntilDeliver {
			var one [][]string
			for _, w := range waves {
				for _, name := range w {
					one = append(one, []string{name})
				}
			}
			waves = one
		}
		e.descriptorWaves = append(e.descriptorWaves, waves...)
	}
	return nil
}

func (e *Engine) take(ctx context.Context, cluster string) (context.Context, Taken, error) {
	return Take(ctx, e.store(), e.Nodes, TakeRequest{
		Cluster: cluster, Executor: e.Executor, Read: e.req.All, Raise: e.req.All,
		Lease: e.lease(), RequireAll: e.RequireAllFences, RequireCurrent: e.RequireCurrentFence,
		TrustGeneration: e.TrustGeneration, Secrets: e.Secrets, Trust: e.Trust,
	})
}

// Start takes the run's fence over every node of the cluster with Take, gives the run its ID and
// saves its record. It returns the context that carries the fencing token. Every call of the run
// must use it.
func (e *Engine) Start(ctx context.Context, rec *Record) (context.Context, Taken, error) {
	if err := e.allowed(ctx); err != nil {
		return ctx, Taken{}, err
	}
	ctx, taken, err := e.take(ctx, rec.Cluster)
	if err != nil {
		return ctx, taken, err
	}
	now := time.Now().UTC()
	rec.Fence, rec.Cluster, rec.Handover = taken.Record.Fence, taken.Record.Cluster, taken.Record.Handover
	e.decidedInputs(rec)
	rec.ID = fmt.Sprintf("%s-%s-%d", rec.Cluster, now.Format("20060102"), rec.Fence.Generation)
	rec.State, rec.Started, rec.Updated = Running, now, now
	e.mu.Lock()
	e.rec, e.version = rec, taken.Version
	e.mu.Unlock()
	if err := e.save(ctx); err != nil {
		return ctx, taken, err
	}
	if err := e.planStages(ctx, nil); err != nil {
		return ctx, taken, e.fail(ctx, err)
	}
	return ctx, taken, nil
}

// decidedInputs records what the front end decided after Plan: whether the run withholds config,
// and the version of the config each node gets.
func (e *Engine) decidedInputs(rec *Record) {
	rec.Inputs.ConfigWithheld = e.Withheld()
	for name, n := range e.nodes {
		version := n.version
		if d := e.Delivery(name); d != nil {
			version = d.Version
		}
		if version == "" {
			continue
		}
		if rec.Inputs.Documents == nil {
			rec.Inputs.Documents = map[string]string{}
		}
		rec.Inputs.Documents[name] = version
	}
}

// save saves the record.
func (e *Engine) save(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec == nil {
		return nil
	}
	e.rec.Updated = time.Now().UTC()
	version, err := e.store().Save(ctx, e.rec, e.version)
	if err != nil {
		return fmt.Errorf("save the run record: %w", err)
	}
	e.version = version
	return nil
}

// nodeRecord returns the node's record in the run's current stage, or else in the last stage of the
// plan that took the node. It is nil before Start.
func (e *Engine) nodeRecord(name string) *NodeRecord {
	if e.rec == nil {
		return nil
	}
	if e.at < len(e.rec.Plan) {
		if nr := e.rec.Plan[e.at].Nodes[name]; nr != nil {
			return nr
		}
	}
	return resumedNode(e.rec, name)
}

// mark records the node's state and step and saves the record. Once a node is done, an error left
// by an interrupted run is cleared.
func (e *Engine) mark(ctx context.Context, n *node, state NodeState, step string) error {
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		r.State, r.Step, r.Held = state, step, n.held
		if state == Done {
			r.Error = ""
		}
	}
	e.mu.Unlock()
	return e.save(ctx)
}

// saveAfterStop limits a save that runs after the run's context has ended, so that a store that
// does not answer cannot delay the end for long.
const saveAfterStop = time.Minute

// afterStop returns a context that outlives ctx but ends after saveAfterStop.
func afterStop(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), saveAfterStop)
}

// markFailed records the node's error and saves the record. The state becomes Failed, with these
// exceptions:
//
//   - A node that fell back keeps that state.
//   - A stop leaves the node's state as it is.
//   - A node whose trial was rolled back becomes Pending, as before the delivery.
//
// The save also runs after the run's context has ended, for at most saveAfterStop. If it fails,
// this is a warning.
func (e *Engine) markFailed(ctx context.Context, n *node, err error) {
	stopped := stopping(ctx)
	_, rolledBack := errors.AsType[*TrialRolledBackError](err)
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		switch {
		case rolledBack:
			r.State, r.Step, r.Trial, r.Expect = Pending, "", nil, nil
		case r.State != FellBack && !stopped:
			r.State = NodeFailed
		}
		r.Held, r.Error = n.held, err.Error()
	}
	e.mu.Unlock()
	ctx, cancel := afterStop(ctx)
	defer cancel()
	if err := e.save(ctx); err != nil {
		e.warn("%s: %v", n.name, err)
	}
}

// allowed returns an error once the run may not send anything more. This happens when its context
// ended, when a node refused it because of a newer fence, or when its lease lapsed.
func (e *Engine) allowed(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if e.isFenced() {
		return ErrFenced
	}
	return checkLease(e.lease())
}

// checkLease returns an error once the lease has lapsed.
func checkLease(l Lease) error {
	if err := l.Check(time.Now().Round(0)); err != nil {
		return fmt.Errorf("the run's lease: %w", err)
	}
	return nil
}

// fencedSignal returns the context that ends once a node refused the run because of a newer fence.
func (e *Engine) fencedSignal() context.Context {
	e.fenceOnce.Do(func() { e.fenced, e.fence = context.WithCancelCause(context.Background()) })
	return e.fenced
}

// isFenced reports whether a node refused the run because of a newer fence.
func (e *Engine) isFenced() bool { return e.fencedSignal().Err() != nil }

// noteFenced ends the run and its completion steps if err is a node's refusal because of a newer
// fence. No other goroutine of the run then sends anything.
func (e *Engine) noteFenced(err error) {
	if _, fenced := Fenced(err); !fenced {
		return
	}
	e.fencedSignal()
	e.fence(ErrFenced)
	if e.cancel != nil {
		e.cancel(ErrFenced)
	}
}

// stopping reports whether the run's context ended because of a stop, such as Ctrl-C, and not
// because of a newer fence.
func stopping(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), ErrFenced)
}

// completing returns the context for a completion step, such as releasing a node. Such a step also
// runs after a stop, so the context outlives ctx and is limited by the run's timeout. A newer fence
// still ends it, even if it is found after the stop. If there already is a newer fence, completing
// returns an error, because the newer executor now owns the nodes.
func (e *Engine) completing(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if cause := context.Cause(ctx); errors.Is(cause, ErrFenced) {
		return nil, nil, cause
	}
	if e.isFenced() {
		return nil, nil, ErrFenced
	}
	c, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	c, cancelTimeout := context.WithTimeout(c, e.timeout())
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(context.Cause(ctx), ErrFenced) {
			cancel(ErrFenced)
		}
	})
	stopFenced := context.AfterFunc(e.fencedSignal(), func() { cancel(ErrFenced) })
	return c, func() {
		stop()
		stopFenced()
		cancelTimeout()
		cancel(nil)
	}, nil
}

// dispatch must be called before each side effect on a node. It records the step and, in expect,
// what the node will report once the step took effect. It checks before and after saving the record
// that the lease and the run's context still allow it. If dispatch returns an error, the side
// effect must not be sent.
func (e *Engine) dispatch(ctx context.Context, n *node, state NodeState, step string, expect *Expect) error {
	if err := e.allowed(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	if r := e.nodeRecord(n.name); r != nil {
		r.State, r.Step, r.Held, r.Dispatched, r.Expect = state, step, n.held, time.Now().UTC(), expect
	}
	e.mu.Unlock()
	if err := e.save(ctx); err != nil {
		return err
	}
	return e.allowed(ctx)
}

// runNode returns the run's node called name. For a node the run did not plan, such as in a
// confirmation without a plan, it returns a new one.
func (e *Engine) runNode(name string) *node {
	if n := e.nodes[name]; n != nil {
		return n
	}
	return &node{name: name}
}

// Record returns a copy of the run's current record, or nil before Start or Resume.
func (e *Engine) Record() *Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec == nil {
		return nil
	}
	rec := *e.rec
	return &rec
}

// started reports whether the run has a record, which Start or Resume sets.
func (e *Engine) started() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rec != nil
}

// progress is the result of a step.
type progress struct {
	// Wave are the nodes the step took. Done is set once no wave is left.
	Wave []string
	Done bool
}

// step runs the next wave, which is one coordinator or a batch of nodes in parallel. It takes each
// node as far as the run's Until. If nodes of a batch fail, the others still reach their next safe
// point, and the errors are joined. If a node refuses the run because of a newer fence, the run's
// context ends, no other node is sent anything, and the run is recorded as Fenced.
func (e *Engine) step(ctx context.Context) (progress, error) {
	var waves [][]string
	for {
		if e.at >= len(e.rec.Plan) {
			return progress{Done: true}, nil
		}
		if e.wave == 0 {
			skipped, err := e.beginStage(ctx)
			if err != nil {
				return progress{}, e.fail(ctx, err)
			}
			if skipped {
				e.at++
				continue
			}
		}
		if waves = e.rec.Plan[e.at].Waves; e.wave < len(waves) {
			break
		}
		if err := e.endStage(ctx); err != nil {
			return progress{}, e.fail(ctx, err)
		}
	}
	wave := waves[e.wave]
	e.wave++
	e.ran++
	// A descriptor's facts are read once per wave. The plan already read them for the first wave,
	// and the start of a planned stage read them for the stage's first wave.
	if e.wave > 1 {
		e.refresh(ctx)
	}
	// A planned stage can deliver only config, even in an upgrade, and it has its own version of
	// the config.
	configStage, planned := e.configStage(), e.at < len(e.planners)
	// Decide when the run settles before its first change. A reboot or an upgrade settles before
	// its first wave. A delivery settles before the first node that does not run the config yet,
	// which only deliverNode finds out.
	deliveries := e.req.Kind == KindDeliver || planned && configStage
	// If the interrupted run stopped while it settled, finish that first.
	if e.ran == 1 {
		if err := e.settleResumed(ctx); err != nil {
			return progress{}, e.halt(ctx, err)
		}
	}
	// If the interrupted run already finished this wave, the run settles only if it changes one of
	// its nodes again. As in a delivery, it then settles before that node and after the wave.
	finished := e.finishedBefore(wave)
	if finished {
		e.say("%s: finished before the run was resumed; settled around only if changed again", strs.And(wave))
	}
	settles := !deliveries && !finished
	if settles {
		if err := e.settleFirst(ctx, wave); err != nil {
			return progress{}, e.halt(ctx, err)
		}
	}
	e.mu.Lock()
	e.rec.Current, e.rec.Settling = wave, nil
	if settles {
		e.rec.Settling = wave
	}
	e.mu.Unlock()
	errs := make([]error, len(wave))
	delivered := make([]bool, len(wave))
	var wg sync.WaitGroup
	for i, name := range wave {
		wg.Go(func() {
			n := e.nodes[name]
			var err error
			switch {
			case planned && (configStage || e.req.Kind == KindDeliver):
				if err = e.stageVersion(ctx, n); err == nil {
					delivered[i], err = e.deliverNode(ctx, n)
				}
			case e.req.Kind == KindDeliver:
				delivered[i], err = e.deliverNode(ctx, n)
			case e.req.Kind == KindDisrupt:
				err = e.disruptNode(ctx, n)
			case e.req.Kind == KindReboot:
				err = e.rebootNode(ctx, n)
			default:
				err = e.upgradeNode(ctx, n)
			}
			if err == nil && deliveries && !e.req.NoConfirm && e.req.Until != UntilDeliver {
				err = e.deliveryActions(ctx, n, delivered[i])
			}
			// Renew the certificate after the node's other steps. chalkd accepts a certificate on
			// its own only from a node with config, so a first config must come before it.
			if err == nil {
				err = e.renewAfter(ctx, n)
			}
			// A node that stopped at its safe point because of a pause keeps its state.
			if haltedAt(err) {
				errs[i] = err
				return
			}
			if err == nil {
				// If the delivery leaves its trial open, the node stays in the state Trial.
				state, step := Done, ""
				e.mu.Lock()
				if r := e.nodeRecord(name); r != nil && r.State == Trial {
					state, step = Trial, r.Step
				}
				e.mu.Unlock()
				err = e.mark(ctx, n, state, step)
			} else {
				e.markFailed(ctx, n, err)
			}
			errs[i] = err
		})
	}
	wg.Wait()
	e.mu.Lock()
	e.rec.Current = nil
	settling := len(e.rec.Settling) > 0
	e.mu.Unlock()
	if err := errors.Join(errs...); err != nil {
		return progress{Wave: wave}, e.halt(ctx, err)
	}
	// With --until deliver, the run stops after its first delivery and leaves the trial open. It
	// does not settle afterwards.
	if slices.Contains(delivered, true) && e.req.Until == UntilDeliver {
		return progress{Wave: wave, Done: true}, e.end(ctx, Stopped, "until")
	}
	// The degradation expected for the wave's nodes is allowed until the cluster has settled. If
	// the wave changed no node, because all of them already ran the config, there is nothing to
	// settle.
	if settling {
		if err := e.settle(ctx, "after "+strs.And(wave)); err != nil {
			return progress{Wave: wave}, e.halt(ctx, err)
		}
		e.mu.Lock()
		e.rec.Settling = nil
		e.mu.Unlock()
	}
	for _, h := range e.healths {
		h.close(wave)
	}
	return progress{Wave: wave, Done: e.at == len(e.rec.Plan)-1 && e.wave >= len(waves)}, nil
}

// finishedBefore reports whether the interrupted run finished every node of wave in the current
// stage.
func (e *Engine) finishedBefore(wave []string) bool {
	old := e.req.Resume
	if old == nil || e.at >= len(old.Plan) || old.Plan[e.at].Stage != e.rec.Plan[e.at].Stage {
		return false
	}
	nodes := old.Plan[e.at].Nodes
	return !slices.ContainsFunc(wave, func(name string) bool {
		nr := nodes[name]
		return nr == nil || nr.State != Done
	})
}

// settleFirst settles the run once, before the first node it changes. If several nodes of a wave
// call it at the same time, they wait for one settle and all get its result.
func (e *Engine) settleFirst(ctx context.Context, wave []string) error {
	e.settleMu.Lock()
	defer e.settleMu.Unlock()
	if !e.settledOnce {
		e.settledOnce = true
		e.settleErr = e.settle(ctx, "before "+strs.And(wave))
	}
	return e.settleErr
}

// change must be called before a step that changes a node of the current wave: a stage, an
// activation, a reboot or a delivery. The run then settles before the first such step, and again
// after the wave.
func (e *Engine) change(ctx context.Context) error {
	e.mu.Lock()
	wave := e.rec.Current
	e.rec.Settling = wave
	e.mu.Unlock()
	return e.settleFirst(ctx, wave)
}

// settleResumed finishes the settle after a wave if the interrupted run stopped in it. It only
// applies if all nodes of that wave were done. This settle also counts as the one before the first
// node that the resume changes.
func (e *Engine) settleResumed(ctx context.Context) error {
	old := e.req.Resume
	if old == nil || len(old.Settling) == 0 || slices.ContainsFunc(old.Settling, func(name string) bool {
		nr := resumedNode(old, name)
		return nr == nil || nr.State != Done
	}) {
		return nil
	}
	where := "after " + strs.And(old.Settling)
	e.say("run: resumed in its settle %s; settling first", where)
	e.settleMu.Lock()
	defer e.settleMu.Unlock()
	e.settledOnce = true
	e.settleErr = e.settle(ctx, where)
	return e.settleErr
}

// halt ends the run after err. The run is Paused if a pause reached MaxPause. It is Stopped, with
// the reason requested, if a stop request ended a pause or a settle. If anything else failed, fail
// records the end.
func (e *Engine) halt(ctx context.Context, err error) error {
	joined, ok := err.(interface{ Unwrap() []error })
	errs := []error{err}
	if ok {
		errs = joined.Unwrap()
	}
	if slices.ContainsFunc(errs, func(one error) bool { return !haltedAt(one) }) {
		return e.fail(ctx, err)
	}
	saveCtx, cancel := afterStop(ctx)
	defer cancel()
	e.mu.Lock()
	state, why := Paused, e.rec.Reason
	e.mu.Unlock()
	halted := errs[0]
	if stopped, ok := errors.AsType[*StoppedError](halted); ok {
		state, why, halted = Stopped, "requested", stopped
	} else {
		halted, _ = errors.AsType[*PausedError](halted)
	}
	if serr := e.end(saveCtx, state, why); serr != nil {
		return errors.Join(halted, serr)
	}
	return halted
}

// haltedAt reports whether err stopped a node at a safe point. This happens when a pause reached
// MaxPause, or when a stop was requested during a pause or a settle.
func haltedAt(err error) bool {
	_, paused := errors.AsType[*PausedError](err)
	_, stopped := errors.AsType[*StoppedError](err)
	return paused || stopped
}

// Run steps until every wave has run, a step fails, or the context's Stopper requests a stop. Such
// a stop takes effect between two waves and returns a *StoppedError. Run prints a summary of a
// successful run and records how the run ended. A context that ends after the last node was done
// does not change the result.
func (e *Engine) Run(ctx context.Context) error {
	var stop <-chan struct{}
	if s := StopperOf(ctx); s != nil {
		var done func()
		stop, done = s.listen()
		defer done()
	}
	e.stopRequested = stop
	ctx, e.cancel = context.WithCancelCause(ctx)
	defer e.cancel(nil)
	defer e.watchHealth(ctx)()
	if e.degradedStart != "" {
		e.say("cluster: the run starts on a degraded cluster: --allow-degraded=%q", e.degradedStart)
	}
	for {
		p, err := e.step(ctx)
		if err != nil {
			return err
		}
		if p.Done {
			break
		}
		select {
		case <-stop:
			saveCtx, cancel := afterStop(ctx)
			defer cancel()
			if err := e.end(saveCtx, Stopped, "requested"); err != nil {
				return err
			}
			return e.stopped(p.Wave)
		default:
		}
	}
	e.summary()
	if e.rec.State != Running {
		return nil
	}
	state, reason := Succeeded, ""
	switch {
	case e.req.Until == UntilStage || e.req.Until == UntilActivate:
		state, reason = Stopped, "until"
	case e.rec.Reason == ReasonNotHandedOver:
		reason = ReasonNotHandedOver
	}
	saveCtx, cancel := afterStop(ctx)
	defer cancel()
	return e.end(saveCtx, state, reason)
}

// fail records why the run failed and returns err:
//
//   - Fenced, with the newer fence, if a node refused the run because of one.
//   - Stopped, with the reason requested, if the run's context ended because of a stop.
//   - RolledBack, if every node's error is a trial that was rolled back.
//   - Failed otherwise.
//
// A failed delivery also prints what the nodes run. The record is saved even after the run's
// context has ended, for at most saveAfterStop.
func (e *Engine) fail(ctx context.Context, err error) error {
	state, reason := Failed, ""
	saveCtx, cancel := afterStop(ctx)
	defer cancel()
	switch accepted, fenced := Fenced(err); {
	case fenced:
		if serr := e.end(saveCtx, FencedOut, accepted); serr != nil {
			e.warn("%v", serr)
		}
		return fencedError{withoutCancels(err)}
	case stopping(ctx):
		state, reason = Stopped, "requested"
	case e.req.Kind == KindDeliver:
		if rolledBackAlone(err) {
			state = RolledBack
		}
		e.deliverySummary(ctx)
	}
	if serr := e.end(saveCtx, state, reason); serr != nil {
		return errors.Join(err, serr)
	}
	return err
}

// rolledBackAlone reports whether err, or every error joined in it, is a trial that was rolled
// back.
func rolledBackAlone(err error) bool {
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	return !slices.ContainsFunc(errs, func(one error) bool {
		_, ok := errors.AsType[*TrialRolledBackError](one)
		return !ok
	})
}

// fencedError is the error of a run that was stopped by a newer fence. It matches ErrFenced, but
// its text is only the node's refusal. The caller adds that another run took over, so the message
// says it once.
type fencedError struct{ err error }

func (f fencedError) Error() string   { return f.err.Error() }
func (f fencedError) Unwrap() []error { return []error{ErrFenced, f.err} }

// withoutCancels removes the calls that the run's own end cancelled from err, the joined errors of
// a batch. When a fence stops the run, these are the calls to the other nodes. If nothing else is
// left, err is returned unchanged.
func withoutCancels(err error) error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return err
	}
	var kept []error
	for _, e := range joined.Unwrap() {
		if _, refused := Fenced(e); refused || !cancelled(e) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		return err
	}
	return errors.Join(kept...)
}

// cancelled reports whether err is a call that was cancelled because the run ended.
func cancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, ErrFenced) || connect.CodeOf(err) == connect.CodeCanceled
}

// end records how the run ended. If it failed or a stop was requested, it also records what is left
// open on the nodes.
func (e *Engine) end(ctx context.Context, state RunState, reason string) error {
	e.mu.Lock()
	e.rec.State, e.rec.Reason = state, reason
	// A stage that already succeeded keeps its state. A refused resume can leave such a stage.
	if i := min(e.at, len(e.rec.Plan)-1); i >= 0 && e.rec.Plan[i].State != Succeeded {
		e.rec.Plan[i].State = state
	}
	e.rec.Open = nil
	if state != Paused {
		e.rec.Health = nil
	}
	if state == Failed || reason == "requested" {
		e.rec.Open = e.open()
	}
	e.mu.Unlock()
	return e.save(ctx)
}

// summary prints what a successful run did.
func (e *Engine) summary() {
	if e.req.Kind == KindDeliver || e.req.Kind == KindReboot || e.req.Kind == KindDisrupt {
		return
	}
	images := map[string]bool{}
	for _, img := range e.req.Images {
		images[img.Name()] = true
	}
	names := strings.Join(slices.Sorted(maps.Keys(images)), ", ")
	count := strs.Count(len(e.nodes), "node")
	rollback := e.req.Kind == KindRollback
	switch {
	case rollback && e.req.Until == UntilActivate:
		e.say("staged %s on %s; it boots with their next reboot, which chalkctl node reboot runs, and an upgrade to the image they run leaves it staged", e.rollbackTo, count)
	case rollback:
		e.say("rolled back %s to %s", count, e.rollbackTo)
	case e.req.Until == UntilStage:
		e.say("staged %s on %s; chalkctl node activate makes it boot next", names, count)
	case e.req.Until == UntilActivate:
		e.say("activated %s on %s; it boots with their next reboot, which chalkctl node reboot runs", names, count)
	default:
		e.say("upgraded %s to %s", count, names)
	}
}

// call is Nodes.Call, but it ends the run's context if the node refuses the call because of a newer
// fence. No other goroutine of the run then sends anything.
func (e *Engine) call(ctx context.Context, name string, fn func(conn *client.Conn) error) error {
	err := e.Nodes.Call(ctx, name, fn)
	e.noteFenced(err)
	return err
}
