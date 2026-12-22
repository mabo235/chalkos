package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

// DefaultTimeout is the limit for each call of a Step to a node if Driver.Timeout is zero.
const DefaultTimeout = 10 * time.Minute

// NodeRequeue is the RequeueAfter of a Step that waits for nodes.
const NodeRequeue = 5 * time.Second

// GuardRequeue is the RequeueAfter of a Step at a guard that has neither Until nor a RETRY delay.
// Only a change in the cluster can pass such a guard.
const GuardRequeue = time.Minute

// Node is a node of the rotation, as the caller describes it.
type Node struct {
	// Name is the node's name, as in its certificate.
	Name string
	// Address is the host:port of its chalkd. A custom Driver.Call may ignore it.
	Address string
	// Documents are the node's config documents. Flavors read their part of the node from them,
	// such as its Kubernetes type. They also decide which materials the node gets.
	Documents []config.Document
	// Declarations are the managed materials that the node's image declares. They decide which
	// materials the node gets, and with nil it gets none. The caller must read them from the image
	// itself, never from the node.
	Declarations *materials.Declarations
}

// Request says what a Step should do.
type Request struct {
	// Target is what rotates: the cluster CA, the node issuer, or a material or group. It belongs
	// to the cluster of the passed nodes. A Step fails with *clustersecrets.ErrRotationRuns while
	// the secrets record a rotation of another target in that cluster.
	Target clustersecrets.Target
	// Declarations are the materials that the images of the target's cluster declare. The begin
	// uses them to generate the new values. Nil for the cluster CA and the node issuer.
	Declarations *materials.Declarations
	// Bundle has the orchestration descriptor and the hook table of the cluster's images. If the
	// descriptor declares a rotation of the target, the target rotates that way. Otherwise it
	// rotates generically. Nil for an image without a descriptor.
	Bundle *orchestration.Bundle
	// Begin starts a rotation of Target if the secrets record none. Without Begin, the Step then
	// fails with ErrNoRotation.
	Begin bool
	// FinishNow finishes without waiting for overridable guards. Examples are the cluster CA's old
	// client certificates, or the token lifetime after a leak of the service-account key. A guard
	// that protects data is not overridable and still holds, such as that of an encryption key
	// while etcd has objects encrypted with it. FinishNow may be set on any Step, including the one
	// that begins.
	FinishNow bool
	// Outputs, when set, makes the finish wait while an output derived from the rotation's
	// materials is stale, such as a kubeconfig issued by the old CA. With nil, no outputs are
	// checked.
	Outputs Outputs
	// IgnoreRevoked makes every passed node take part, including revoked and retired ones.
	IgnoreRevoked bool
}

// Progress describes what a Step did and what the rotation waits for.
type Progress struct {
	// Rotation is the rotation in the secrets of the target's cluster after the Step. Nil once it
	// ended.
	Rotation *clustersecrets.Rotation
	// Saved is the transition that the Step saved, or TransitionNone if it saved none. A Step saves
	// at most one.
	Saved Transition
	// WaitingFor is what stops the rotation from moving on. If it is zero, the next Step moves on.
	WaitingFor WaitingFor
	// RequeueAfter is how long to wait before the next Step. While the rotation waits for nodes, it
	// is NodeRequeue. At the guards it is the shortest of these: the time to a Time guard's Until,
	// a RETRY's After, and GuardRequeue for any other guard. If it is zero and Finished is nil,
	// step again now.
	RequeueAfter time.Duration
	// Passed are the guards that Request.FinishNow skipped. Set on the Step that saved the finish.
	Passed []Guard
	// Finished is set on the Step that ended the rotation.
	Finished *Finished
	// Warnings are problems that did not fail the Step, such as the warnings of a node about a
	// delivery, as "<node>: <warning>".
	Warnings []string
}

// WaitingFor lists what stops the rotation from moving on: nodes that have not confirmed the phase,
// or the guards of its finish.
type WaitingFor struct {
	// Guards are the guards that hold the finish, in the order in which the rotation returned them.
	Guards []Guard
	// Nodes are the nodes that have not confirmed the phase yet, in the order the caller passed.
	Nodes []NodeWait
}

// GuardKind says what a guard waits for.
type GuardKind string

const (
	// GuardTime passes by itself at Until.
	GuardTime GuardKind = "Time"
	// GuardHook passes once a read hook of the flavor answers OK.
	GuardHook GuardKind = "Hook"
	// GuardOutputs passes once no tracked output derived from the rotation's materials is stale.
	GuardOutputs GuardKind = "Outputs"
)

// Guard delays the finish of a rotation. It waits for the old cluster CA's client certificates to
// expire, for a flavor's hook to say that its cluster stopped using the old value, or for tracked
// outputs that the old value issued.
type Guard struct {
	Target clustersecrets.Target
	Kind   GuardKind
	// Name is unique among the guards of one rotation: clientCertificates, finishAfter, outputs, or
	// the key in the descriptor's finishGuards, such as tokensCurrent.
	Name string
	// Reason says in one line what the guard waits for. It is "not asked" for a hook guard that
	// finishNow passed without calling its hook.
	Reason string
	// Until is when a Time guard passes by itself.
	Until time.Time
	// Overridable says that Request.FinishNow passes the guard.
	Overridable bool
	// Hook is the last answer of a Hook guard. Nil if the hook was not asked.
	Hook *HookAnswer
	// Outputs are the stale outputs of an Outputs guard.
	Outputs []StaleOutput
	// Overdue is set if the guard still holds although its expectWithin has passed since the
	// refresh was applied.
	Overdue bool
}

// HookAnswer is the answer of a guard's hook, and the node that gave it.
type HookAnswer struct {
	Hook, Node string
	// Answer is RETRY, "DENIED <reason>" with the reason's domain removed, or UNANSWERED. The last
	// one means that the hook failed, ran out of time or did not reach a node.
	Answer  string
	Message string
	// After is the delay of a RETRY.
	After time.Duration
}

// NodeWait is a node that has not confirmed the phase.
type NodeWait struct {
	// Node is the node's name.
	Node string
	// What says what the rotation waits for, as it reads after "waiting for ", such as "w1 to trust
	// the cluster CAs" or "etcd's members to be healthy".
	What string
	// Err is why the last check did not pass, or the error of the failed delivery.
	Err error
	// Failed is set if a delivery to the node failed. Otherwise the node has only not confirmed
	// yet.
	Failed bool
	// Unanswered is set if the node's chalkd did not answer a question that the driver must ask
	// before it sends anything, such as the state of a control plane's etcd members before its
	// turn.
	Unanswered bool
}

// Finished describes the state after a rotation has ended.
type Finished struct {
	Target clustersecrets.Target
	// State is the state of the nodes, as it reads after "rotation <target> is finished: ".
	State string
	// Advice describes what the finish cannot reach, such as client files that have to be issued
	// again. Empty if there is none.
	Advice string
}

// PhaseError is a failure of a Step within the current phase. A later Step continues the phase.
// What the failed Step delivered stays delivered.
type PhaseError struct {
	Target   clustersecrets.Target
	Rotation clustersecrets.Rotation
	// Started is false if the phase stopped before the Step sent anything to a node.
	Started bool
	Err     error
}

func (e *PhaseError) Error() string { return e.Err.Error() }
func (e *PhaseError) Unwrap() error { return e.Err }

// ErrNoRotation is returned by a Step without Request.Begin while the secrets record no rotation.
var ErrNoRotation = errors.New("the secrets record no rotation")

// Driver runs the Steps of rotations. Calls on one Driver run one at a time.
//
// For the current phase, the Driver remembers which nodes it sent a delivery and what it reported.
// A Step thus neither repeats a delivery that a node is still applying nor a line. It also
// remembers which nodes it skipped as revoked. Losing the Driver, for example when a controller
// restarts, loses no progress: the next Step finds the phase on the nodes and in the Store.
//
// A Driver serves only the cluster of its target. Keep one Driver per cluster and never share it.
// When the Store records another rotation, the Driver forgets what it remembered. It recognises a
// rotation by its Target and Begun, so this also works if a rotation ended and another began
// without this Driver.
//
// Only one Driver may step a cluster's rotation at a time. chalkctl holds the cluster's run lock
// for this, and a provider only steps while it holds its leader election. Two concurrent writers
// are not supported, because a Step delivers what it issued before its Save can find the conflict.
// As a safeguard, a Step loads the Store again before each batch of deliveries. If the version
// changed since its Load, it delivers nothing more and fails with ErrConflict.
type Driver struct {
	// Flavors are the flavors that the caller knows. They decide the nodes' roles, and so which
	// materials the nodes get, and report which nodes hold the node issuer.
	Flavors flavor.Set
	// Client is the caller's name in the admin certificates that the driver issues from the
	// secrets, such as the name of a provider. chalkd's logs show it. It is not needed if Call is
	// set.
	Client string
	// Timeout is the limit for each call to a node, and for each step that a control plane runs for
	// a rotation, such as rewriting the encrypted objects. A delivery that a node has not confirmed
	// within it is sent again. Zero means DefaultTimeout.
	Timeout time.Duration
	// Say, when set, receives each line of the rotation's progress.
	Say func(format string, args ...any)
	// Call, when set, runs fn on a connection to the installed node n and then closes the
	// connection. It must verify the node against the cluster CAs that s trusts, and use an admin
	// certificate of s. Its error must include the node's name, as with flavor.Named. It must not
	// call the node before fn, so that fn can read the certificate of a node that refuses the admin
	// certificate.
	//
	// With nil, the driver dials n.Address with sdk.Dial and verifies n.Name with sdk.TrustOf(s).
	// Run.Converge calls Call for up to eight nodes at once, so it must be safe for concurrent use.
	Call func(ctx context.Context, s clustersecrets.Secrets, n Node, fn func(conn *client.Conn) error) error

	mu sync.Mutex
	m  memo
	// fake, when set, runs every target in place of its real rotation. Only tests set it.
	fake rotations
}

// memo is what a Driver remembers about one rotation between Steps.
//
// A Driver that lost its memo repeats deliveries to nodes that have not confirmed the phase, and
// the nodes apply them again. If a Driver is replaced between a delivery to a late node and its
// confirmation, the rotation moves on from the applied phase without recording it as applied again.
// ConvergeInTurn then also does not ask ready about that node once more. The switch time is still
// right, because the secrets record a late switch before it is sent.
type memo struct {
	// rotation is the rotation that the memo is about. The zero key means none.
	rotation rotationKey
	// phase is the phase that delivered, once and late belong to. said is the last phase whose
	// first line was reported.
	phase, said phaseKey
	// late is set once the Driver sent something of the phase to a node after the phase was
	// applied, for example to a node added since. The Step at which every node confirms then
	// records it as applied again.
	late bool
	// lateSent has the deliveries, by deliveryKey, that were sent after the phase was applied.
	lateSent map[string]bool
	// revoked are the nodes that the rotation skips as revoked or retired, with the reason. A
	// skipped node stays skipped, because it missed the earlier phases. named are those that were
	// already reported.
	revoked map[string]string
	named   map[string]bool
	// checked are the nodes with a cutoff whose certificate was read in this rotation and was
	// issued after the cutoff.
	checked map[string]bool
	// delivered is when the driver last sent each delivery, by deliveryKey.
	delivered map[string]time.Time
	// once are the lines that were already reported in this phase.
	once map[string]bool
	// done is the time that Run.Done recorded for each action.
	done map[string]time.Time
}

// rotationKey identifies a rotation by its target and its begin time in Unix nanoseconds.
type rotationKey struct {
	target string
	begun  int64
}

func rotationKeyOf(r *clustersecrets.Rotation) rotationKey {
	if r == nil {
		return rotationKey{}
	}
	return rotationKey{r.Target, r.Begun.UnixNano()}
}

// phaseKey identifies a phase by its rotation's target and its name. The zero key means no
// rotation.
type phaseKey struct {
	target string
	phase  clustersecrets.Phase
}

func keyOf(r *clustersecrets.Rotation) phaseKey {
	if r == nil {
		return phaseKey{}
	}
	return phaseKey{r.Target, r.Phase}
}

func (d *Driver) say(format string, args ...any) {
	if d.Say != nil {
		d.Say(format, args...)
	}
}

func (d *Driver) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return DefaultTimeout
}

// Step does one bounded unit of work on the rotation in req, and saves at most one transition to
// store. It does one of these:
//   - begin the rotation
//   - bring nodes to the phase, one control plane in turn or the other nodes side by side
//   - record the phase as applied once every node confirms it
//   - move to the next phase
//
// Every Step checks every node against the current secrets. A node added during a phase is
// therefore brought to it too, and a node that does not answer stops the phase from being applied.
// Step never polls. Progress says what it waits for and when to step again.
//
// Pass the coordinators first in nodes, and keep the same order on every Step. chalkctl uses the
// order of the cluster files, and a provider sorts by name. Control planes take a phase in this
// order, and one that is still applying an earlier delivery only holds back those after it. If the
// order changed, two control planes could restart at once.
func (d *Driver) Step(ctx context.Context, store Store, nodes []Node, req Request) (Progress, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, version, err := store.Load(ctx)
	if err != nil {
		return Progress{}, err
	}
	t, cluster := req.Target, req.Target.Cluster
	if err := s.CheckCluster(cluster); err != nil {
		return Progress{}, err
	}
	// rot is a copy of the loaded rotation. Later changes to s do not affect it.
	rot := progressOf(s).Rotation
	switch {
	case rot == nil && !req.Begin:
		return Progress{}, ErrNoRotation
	case rot != nil && rot.Target != t.Name:
		return progressOf(s), &clustersecrets.ErrRotationRuns{Target: clustersecrets.Target{Cluster: cluster, Name: rot.Target}, Phase: rot.Phase}
	}
	rotator, err := rotatorOf(req.Bundle, t, req.Declarations, rot)
	if d.fake != nil {
		rotator, err = d.fake, nil
	}
	if err != nil {
		return progressOf(s), err
	}
	if rk := rotationKeyOf(rot); rk != d.m.rotation {
		d.m = memo{rotation: rk}
	}
	key := keyOf(rot)
	if key != d.m.phase || d.m.delivered == nil {
		d.m.phase, d.m.delivered, d.m.once, d.m.lateSent = key, map[string]time.Time{}, map[string]bool{}, map[string]bool{}
		d.m.late = false
	}
	// Skip a node if its name is retired, or if its certificate was issued before its name's
	// cutoff. If the name has a cutoff but the certificate cannot be read, wait until it can.
	var held []NodeWait
	if !req.IgnoreRevoked {
		held = d.skipRevoked(ctx, s, cluster, nodes)
	} else {
		// Every passed node takes part, even those that an earlier Step skipped. A later Step
		// without IgnoreRevoked checks them again.
		d.m.revoked, d.m.named, d.m.checked = nil, nil, nil
	}
	d.nameSkipped(nodes)
	r := d.newRun(s, cluster, nodes)
	r.store, r.version = store, version
	if req.Bundle != nil && req.Bundle.Descriptor != nil {
		if r.descriptor, err = orchestration.Compile(req.Bundle); err != nil {
			return progressOf(s), err
		}
	}
	r.hold(held)
	// Check this on every Step, since a node issuer holder may join after the begin with an image
	// that cannot receive the node issuer.
	if rot == nil {
		names, _ := t.Materials(req.Declarations)
		r.rot = clustersecrets.Rotation{Target: t.Name, Materials: names, Phase: clustersecrets.PhaseAccept}
	}
	if err := r.checkHolders(); err != nil {
		if rot != nil {
			return progressOf(s), &PhaseError{Target: t, Rotation: *rot, Err: err}
		}
		return progressOf(s), err
	}
	if rot == nil {
		if err := rotator.CheckStart(ctx, r); err != nil {
			return progressOf(s), err
		}
		if err := s.BeginRotation(t, req.Declarations, time.Now()); err != nil {
			return progressOf(s), err
		}
		if err := store.Save(ctx, s, version, TransitionBegin); err != nil {
			return Progress{}, err
		}
		// Keep the memo for the new rotation, as it has the revoked nodes that were just checked.
		d.m.rotation = rotationKeyOf(s.Rotation)
		p := r.progress(s, TransitionBegin)
		for _, name := range s.Rotation.Materials {
			if req.Declarations.Materials[name].CrossSign && s.CrossSignedOf(name) == "" {
				p.Warnings = append(p.Warnings, fmt.Sprintf("materials.%s asks to be cross-signed, and its current CA cannot sign one (made before crossSign was set): clients that trust it alone lose servers of the new CA from the switch until they are refreshed; the next rotation cross-signs", name))
			}
		}
		return p, nil
	}
	if !rot.Applied {
		if d.m.said != key {
			d.m.said = key
			d.say("%s: the %s phase", t, rot.Phase)
		}
	}
	waits, err := rotator.Converge(ctx, r)
	if err := r.staleErr(); err != nil {
		// The Store changed since the Load, or could not be loaded, so the Step stopped delivering.
		return r.progress(s, TransitionNone), err
	}
	if err != nil {
		return r.progress(s, TransitionNone), &PhaseError{Target: t, Rotation: *rot, Started: true, Err: err}
	}
	if r.wantsLateSwitch() {
		// A node needs the switch during the refresh. Record that in the secrets before sending it.
		// Any Driver then moves the switch time once the node confirms.
		p := r.progress(s, TransitionNone)
		if err := s.MarkLateSwitch(); err != nil {
			return p, err
		}
		if err := store.Save(ctx, s, version, TransitionNone); err != nil {
			return p, err
		}
		return progressOf(s), nil
	}
	// The phase cannot be applied while a node's certificate is not yet checked against its cutoff.
	waits = append(waits, held...)
	if len(waits) > 0 {
		p := r.progress(s, TransitionNone)
		p.WaitingFor.Nodes, p.RequeueAfter = waits, NodeRequeue
		return p, nil
	}
	// Record an applied phase again if a node confirmed it only since, such as one added late. Do
	// the same for a refresh in which a node was sent the switch, so that the switch time is when
	// every node last applied it.
	if !rot.Applied || d.m.late || rot.LateSwitch {
		p := r.progress(s, TransitionNone)
		if !rot.Applied {
			if err := rotator.Complete(ctx, r); err != nil {
				return p, &PhaseError{Target: t, Rotation: *rot, Started: true, Err: err}
			}
		}
		if err := s.RecordApplied(time.Now()); err != nil {
			return p, err
		}
		if err := store.Save(ctx, s, version, TransitionApplied); err != nil {
			return p, err
		}
		d.m.late = false
		d.say("%s: every node applied the %s phase", t, rot.Phase)
		return r.progress(s, TransitionApplied), nil
	}
	p := r.progress(s, TransitionNone)
	var passed []Guard
	var tr Transition
	switch rot.Phase {
	case clustersecrets.PhaseAccept:
		tr, err = TransitionSwitch, s.SwitchRotation()
	case clustersecrets.PhaseSwitch:
		tr, err = TransitionRefresh, s.RefreshRotation()
	case clustersecrets.PhaseRefresh:
		guards, gerr := rotator.FinishGuards(ctx, r, req.FinishNow)
		if gerr != nil {
			return p, gerr
		}
		og, oerr := outputsGuard(ctx, r, req.Outputs)
		if oerr != nil {
			return p, oerr
		}
		if og != nil {
			guards = append(guards, *og)
		}
		var holding []Guard
		for _, g := range guards {
			g.Target = t
			if req.FinishNow && g.Overridable {
				passed = append(passed, g)
			} else {
				holding = append(holding, g)
			}
		}
		if len(holding) > 0 {
			p.WaitingFor.Guards, p.RequeueAfter = holding, requeueOf(holding)
			return p, nil
		}
		tr, err = TransitionFinish, s.FinishRotation()
	case clustersecrets.PhaseFinish:
		tr, err = TransitionEnd, s.EndRotation()
	}
	if err != nil {
		return p, err
	}
	if err := store.Save(ctx, s, version, tr); err != nil {
		return p, err
	}
	p = r.progress(s, tr)
	p.Passed = passed
	if tr == TransitionEnd {
		state, advice := rotator.Finished(t)
		p.Finished = &Finished{Target: t, State: state, Advice: advice}
	}
	return p, nil
}

// requeueOf returns how long to wait before asking the guards again. It is the shortest wait of all
// guards: the time to a Time guard's Until, a RETRY's After, or GuardRequeue for any other guard.
// The first two are at least a second. Only a change in the cluster passes the other guards.
func requeueOf(guards []Guard) time.Duration {
	var wait time.Duration
	for _, g := range guards {
		d := GuardRequeue
		switch {
		case !g.Until.IsZero():
			d = max(time.Until(g.Until), time.Second)
		case g.Hook != nil && g.Hook.Answer == "RETRY" && g.Hook.After > 0:
			d = max(g.Hook.After, time.Second)
		}
		if wait == 0 || d < wait {
			wait = d
		}
	}
	return wait
}

// skipRevoked decides which nodes the rotation skips, and remembers each with the reason.
// nameSkipped reports them.
//
// A node is skipped if its name is retired, or if the certificate it presents was issued before its
// name's cutoff. This also works if the node refuses the run's admin certificate.
//
// skipRevoked returns the nodes to wait for. Their name has a cutoff, but their certificate cannot
// be read, or it is newer than the cutoff and the node refuses the run. Waiting makes sure that no
// phase gives a revoked node a new certificate.
func (d *Driver) skipRevoked(ctx context.Context, s clustersecrets.Secrets, cluster string, nodes []Node) []NodeWait {
	if d.m.revoked == nil {
		d.m.revoked, d.m.checked = map[string]string{}, map[string]bool{}
	}
	r := d.newRun(s, cluster, nodes)
	var held []NodeWait
	for _, n := range nodes {
		if _, ok := d.m.revoked[n.Name]; ok || d.m.checked[n.Name] {
			continue
		}
		if s.IsRetired(n.Name) {
			d.m.revoked[n.Name] = "retired"
			continue
		}
		cutoff, ok := s.CutoffOf(n.Name)
		if !ok {
			continue
		}
		issued, err := d.issuedAt(ctx, r, n.Name)
		if err != nil && (issued.IsZero() || !issued.Before(cutoff)) {
			held = append(held, NodeWait{Node: n.Name, What: n.Name + "'s certificate to be read, to check it against its cutoff", Err: err})
			continue
		}
		if issued.Before(cutoff) {
			d.m.revoked[n.Name] = fmt.Sprintf("revoked: its certificate was issued %s, before the cutoff %s", issued.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
			continue
		}
		d.m.checked[n.Name] = true
	}
	return held
}

// issuedAt returns when the certificate that the node presents was issued.
//
// A node presents its certificate before it checks the client's. issuedAt can therefore return the
// time together with the call's error if the node refuses the run's admin certificate. A revoked
// node that only trusts the old cluster CA does that after a rotation's switch.
//
// The certificate only counts if it passed the run's verification of the node. Otherwise the time
// is zero, since anyone at the node's address could present such a certificate.
func (d *Driver) issuedAt(ctx context.Context, r *Run, name string) (time.Time, error) {
	var issued time.Time
	ctx, cancel := context.WithTimeout(ctx, r.LookTimeout())
	defer cancel()
	err := r.Call(ctx, name, func(conn *client.Conn) error {
		_, err := conn.Info(ctx, &nodev1.InfoRequest{})
		if peer := conn.PeerCertificates(); len(peer) > 0 {
			issued = pki.IssuedAt(peer[0])
		}
		return err
	})
	return issued, err
}

// nameSkipped reports each passed node that the rotation skips as revoked, once per node.
func (d *Driver) nameSkipped(nodes []Node) {
	var names []string
	for _, n := range nodes {
		if _, ok := d.m.revoked[n.Name]; ok && !d.m.named[n.Name] {
			names = append(names, n.Name)
		}
	}
	if d.m.named == nil {
		d.m.named = map[string]bool{}
	}
	slices.Sort(names)
	for _, name := range names {
		d.m.named[name] = true
		d.say("skipping %s: %s", name, d.m.revoked[name])
	}
}

// progressOf returns the Progress of a Step that changed nothing.
func progressOf(s clustersecrets.Secrets) Progress {
	p := Progress{}
	if r := s.Rotation; r != nil {
		rot := *r
		rot.Materials = slices.Clone(r.Materials)
		p.Rotation = &rot
	}
	return p
}
