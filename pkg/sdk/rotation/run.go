package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
)

// parallel is the number of nodes that Converge works on at the same time.
const parallel = 8

// Run is a flavor's view of a Step: the secrets as the Step loaded them, the participating nodes,
// and calls to these nodes with credentials from the secrets. Its methods are safe for concurrent
// use, because Converge calls the functions of a Convergence from several goroutines.
type Run struct {
	d   *Driver
	s   clustersecrets.Secrets
	rot clustersecrets.Rotation
	// cluster is the name of the cluster of the nodes and the secrets.
	cluster string
	// descriptor is the compiled descriptor of the request's bundle, or nil. Its roles decide which
	// materials a node gets if no flavor of the Driver declares roles.
	descriptor *orchestration.Compiled
	// all are the nodes the caller passed. nodes are those that take part, without the revoked
	// ones.
	all, nodes []Node
	// store is the Step's Store and version the one its Load returned. A batch of deliveries checks
	// that the Store still has this version.
	store   Store
	version string

	// mu guards warnings, stale and lateSwitch. It also guards the Driver's memo and its Say.
	mu       sync.Mutex
	warnings []string
	// stale is the reason why the Run stopped delivering: the Store has another version, or could
	// not be loaded.
	stale error
	// lateSwitch is set when a delivery with Switches was held back because the secrets do not
	// record the late switch yet.
	lateSwitch bool
}

func (d *Driver) newRun(s clustersecrets.Secrets, cluster string, nodes []Node) *Run {
	r := &Run{d: d, s: s, cluster: cluster, all: nodes}
	if rot := s.Rotation; rot != nil {
		r.rot = *rot
	}
	for _, n := range nodes {
		if _, revoked := d.m.revoked[n.Name]; !revoked {
			r.nodes = append(r.nodes, n)
		}
	}
	return r
}

// progress returns the Progress of the Step after it saved t.
func (r *Run) progress(s clustersecrets.Secrets, t Transition) Progress {
	p := progressOf(s)
	r.mu.Lock()
	p.Saved, p.Warnings = t, slices.Clone(r.warnings)
	r.mu.Unlock()
	return p
}

// Secrets returns the secrets as the Step loaded them.
func (r *Run) Secrets() clustersecrets.Secrets { return r.s }

// Rotation returns the rotation that the Step runs. Before the rotation begins, it only has the
// target, its materials and the accept phase.
func (r *Run) Rotation() clustersecrets.Rotation { return r.rot }

// Target returns what the Step rotates.
func (r *Run) Target() clustersecrets.Target {
	return clustersecrets.Target{Cluster: r.cluster, Name: r.rot.Target}
}

// Nodes returns the participating nodes in the order the caller passed, without the revoked ones.
func (r *Run) Nodes() []Node { return r.nodes }

// names returns the names of the participating nodes.
func (r *Run) names() []string {
	names := make([]string, len(r.nodes))
	for i, n := range r.nodes {
		names[i] = n.Name
	}
	return names
}

// Timeout is the limit for each call to a node, and for each step that a control plane runs.
func (r *Run) Timeout() time.Duration { return r.d.timeout() }

// LookTimeout is the limit for a read-only look at a node, such as its status, the Info call when
// dialling, or what a flavor asks before a delivery. A node that takes longer than
// client.CallTimeout for that counts as not answering, even if Timeout allows a longer delivery.
func (r *Run) LookTimeout() time.Duration { return min(r.Timeout(), client.CallTimeout) }

// Say reports a line of the rotation's progress.
func (r *Run) Say(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.d.say(format, args...)
}

// SayOnce reports a line at most once per phase on this Driver. Once every node applied the phase,
// it reports nothing.
func (r *Run) SayOnce(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rot.Applied || r.d.m.once[line] {
		return
	}
	r.d.m.once[line] = true
	r.d.say("%s", line)
}

// Done records that what was done just now. Last returns this time on later Steps of the Driver.
func (r *Run) Done(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.d.m.done == nil {
		r.d.m.done = map[string]time.Time{}
	}
	r.d.m.done[what] = time.Now()
}

// Last returns when Done last recorded what in this rotation. It is zero if this Driver never did,
// for example because it replaced another one. Use it to limit how often a costly action runs, such
// as a guard that triggers its own remedy on every Step.
func (r *Run) Last(what string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.d.m.done[what]
}

// node returns the node with this name among those the caller passed.
func (r *Run) node(name string) (Node, error) {
	for _, n := range r.all {
		if n.Name == name {
			return n, nil
		}
	}
	return Node{}, fmt.Errorf("%s is not among the nodes of the rotation", name)
}

// Call runs fn on a connection to the installed node name, through Driver.Call if that is set. Its
// error includes the node's name.
func (r *Run) Call(ctx context.Context, name string, fn func(conn *client.Conn) error) error {
	n, err := r.node(name)
	if err != nil {
		return err
	}
	if r.d.Call != nil {
		return r.d.Call(ctx, r.s, n, fn)
	}
	if r.d.Client == "" {
		return errors.New("the rotation driver names no client to issue its admin certificate to")
	}
	cert, err := sdk.AdminCertificate(r.s, r.d.Client, time.Now())
	if err != nil {
		return err
	}
	t, err := sdk.TrustOf(r.s)
	if err != nil {
		return err
	}
	t.Name = n.Name
	conn, err := sdk.Dial(n.Address, t, cert)
	if err != nil {
		return flavor.Named(n.Name, err)
	}
	defer conn.Close()
	return flavor.Named(n.Name, fn(conn))
}

// Status reads a node's status within LookTimeout.
func (r *Run) Status(ctx context.Context, name string) (*nodev1.StatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, r.LookTimeout())
	defer cancel()
	var st *nodev1.StatusResponse
	err := r.Call(ctx, name, func(conn *client.Conn) error {
		var err error
		st, err = conn.Status(ctx, &nodev1.StatusRequest{})
		return err
	})
	return st, err
}

// Deliver sends req to a node. The node's warnings are added to those of the Step.
func (r *Run) Deliver(ctx context.Context, name string, req *nodev1.ApplyConfigRequest) error {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout())
	defer cancel()
	return r.Call(ctx, name, func(conn *client.Conn) error {
		resp, err := conn.ApplyConfig(ctx, req)
		if err != nil {
			return err
		}
		r.mu.Lock()
		for _, w := range resp.GetWarnings() {
			r.warnings = append(r.warnings, name+": "+w)
		}
		r.mu.Unlock()
		return nil
	})
}

// DeliverMaterials sends a node its materials. They come from the current secrets and the
// declarations of the node's image. A node whose image declares none gets nothing.
func (r *Run) DeliverMaterials(ctx context.Context, name string) error {
	n, err := r.node(name)
	if err != nil {
		return err
	}
	ms, err := r.cut(n)
	if err != nil || ms == nil {
		return err
	}
	return r.Deliver(ctx, name, &nodev1.ApplyConfigRequest{Materials: ms})
}

// ViaFirst calls fn on the first of the named nodes that answers. It tries the next node if next
// returns true for the error. It returns the node that answered. Its error includes the name of the
// node that failed.
func (r *Run) ViaFirst(ctx context.Context, names []string, next func(error) bool, fn func(conn *client.Conn) error) (string, error) {
	return flavor.ViaFirst(ctx, r.Call, names, next, fn)
}

// unitsGranted returns the units of the node's image that are granted one of the materials in names
// or a leaf issued from one. It returns nil if the node has no declarations. UnitsRestarted then
// waits for every pending unit of the node.
func (r *Run) unitsGranted(name string, names []string) ([]string, error) {
	n, err := r.node(name)
	if err != nil || n.Declarations == nil {
		return nil, err
	}
	return append([]string{}, n.Declarations.UnitsGranted(names)...), nil
}

// cut returns the node's materials from the current secrets and the declarations of its image. The
// flavors of the Driver decide the node's role, or else the descriptor of its image.
func (r *Run) cut(n Node) (*nodev1.Materials, error) {
	return sdkmaterials.For(r.d.Flavors, r.descriptor, r.s, n.Declarations, n.Name, n.Documents, time.Now())
}

// NodeIssuerHolders returns the participating nodes that hold the node issuer, without duplicates.
// The nodes that a flavor reports come first, in the flavors' order. Then come those that only get
// it through their image's declarations, as with an out-of-tree flavor, in the order the caller
// passed.
func (r *Run) NodeIssuerHolders() []string {
	var names []string
	for _, f := range r.d.Flavors {
		h, ok := f.(flavor.NodeIssuerHolders)
		if !ok {
			continue
		}
		for _, name := range h.NodeIssuerHolders(r.Cluster()) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	for _, n := range r.nodes {
		if !slices.Contains(names, n.Name) && r.declaredHolder(n) {
			names = append(names, n.Name)
		}
	}
	return names
}

// declaredHolder reports whether the declarations of the node's image give it the node issuer. If
// its materials cannot be determined, the answer is false, and the node's delivery reports the
// error.
func (r *Run) declaredHolder(n Node) bool {
	if n.Declarations == nil {
		return false
	}
	ms, err := r.cut(n)
	return err == nil && slices.ContainsFunc(ms.GetMaterials(), func(m *nodev1.Material) bool { return m.GetName() == materials.NodeIssuer })
}

// checkHolders refuses a node issuer holder whose materials do not include the node issuer. A
// rotation delivers the node issuer with the materials, so it would wait for this node forever.
func (r *Run) checkHolders() error {
	for _, name := range r.NodeIssuerHolders() {
		n, err := r.node(name)
		if err != nil {
			return err
		}
		if n.Declarations == nil {
			return fmt.Errorf("%s holds the node issuer, but its image declares no materials (it has no %s), so no rotation can deliver it the node issuer; run an image on %s that declares them first", name, contract.SecretsFile, name)
		}
		ms, err := r.cut(n)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if !slices.ContainsFunc(ms.GetMaterials(), func(m *nodev1.Material) bool { return m.GetName() == materials.NodeIssuer }) {
			return fmt.Errorf("%s holds the node issuer, but the materials its image declares give it no %s, so no rotation can deliver it the node issuer; run an image on %s whose %s shares %s with it first", name, materials.NodeIssuer, name, contract.SecretsFile, materials.NodeIssuer)
		}
	}
	return nil
}

// Convergence describes a state that Converge brings a node to.
type Convergence struct {
	// What describes the state after the node's name in a NodeWait, such as "to trust the cluster
	// CAs".
	What string
	// Done and Already are formats for the line reported once a node confirms. They get the node's
	// name. Already is for a node that confirmed before the driver sent it anything. If it is
	// empty, Done is used. If Done is empty too, nothing is reported.
	Done, Already string
	// Deliver sends the node what it has to confirm. Converge calls Deliver and Check for up to
	// eight nodes at once, so both must be safe for concurrent use.
	Deliver func(ctx context.Context, name string) error
	// Check returns nil once the node's status confirms the state. It may also call the node, for
	// example to read its flavor's state.
	Check func(ctx context.Context, name string, st *nodev1.StatusResponse) error
	// Switches marks a delivery in the refresh phase that sends the switch to a node that missed
	// it. The Step first saves the secrets with the late switch marked
	// (clustersecrets.Secrets.MarkLateSwitch), and only the next Step sends the delivery. When the
	// refresh is then recorded as applied, the rotation's switch time moves to that moment. So the
	// switch time is always when every node last applied the switch.
	Switches bool
}

// Converge brings the named nodes to c, a few of them in parallel. A node that does not confirm c
// is sent its delivery and checked once more. It is not sent again within Timeout of the last
// delivery. A failed delivery does not stop the other nodes. Converge returns the nodes that have
// not confirmed c, in order.
func (r *Run) Converge(ctx context.Context, names []string, c Convergence) []NodeWait {
	results, current := make([]*NodeWait, len(names)), r.fence(ctx)
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for i, name := range names {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i] = r.converge(ctx, name, c, current, nil)
		})
	}
	wg.Wait()
	var waits []NodeWait
	for i, w := range results {
		if w == nil {
			r.confirmed(names[i], c)
			continue
		}
		waits = append(waits, *w)
	}
	return waits
}

// ConvergeInTurn brings the named nodes to c one at a time. Control planes need this, because
// restarting them one at a time keeps etcd's quorum.
//
// Each Step sends at most one delivery, to the first node that does not confirm c. ready must pass
// for this node and for every node before it. names must be in the same order on every Step, as
// Driver.Step requires, because a node that is still applying c only holds back the nodes after it.
//
// While the phase is not applied, ready must also pass for each node that confirms c, before the
// next node's turn and before the phase counts as applied. In an applied phase this is only needed
// for a node that was sent c after the phase was applied, such as one added late. ConvergeInTurn
// stops at the first node that does not confirm c or is not ready.
func (r *Run) ConvergeInTurn(ctx context.Context, names []string, c Convergence, ready func(ctx context.Context, name string) *NodeWait) []NodeWait {
	// confirmed are the nodes that already confirmed c. In an applied phase, ready is only asked
	// about them before a delivery.
	var confirmed []string
	current := r.fence(ctx)
	before := func(ctx context.Context, name string) *NodeWait {
		if r.rot.Applied {
			for _, prev := range confirmed {
				if w := ready(ctx, prev); w != nil {
					return w
				}
			}
		}
		return ready(ctx, name)
	}
	for _, name := range names {
		if w := r.converge(ctx, name, c, current, before); w != nil {
			return []NodeWait{*w}
		}
		// In an applied phase, a node that was sent c late counts only once ready passes for it.
		if !r.rot.Applied || r.sentLate(name, c) {
			if w := ready(ctx, name); w != nil {
				return []NodeWait{*w}
			}
		}
		confirmed = append(confirmed, name)
		r.confirmed(name, c)
	}
	return nil
}

// sentLate reports whether the Driver sent c to the node after the phase was applied.
func (r *Run) sentLate(name string, c Convergence) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.d.m.lateSent[deliveryKey(name, c)]
}

// deliveryKey is the key for a node's delivery of c in the Driver's memo.
func deliveryKey(name string, c Convergence) string { return c.What + "\x00" + name }

// converge brings one node to c, and returns nil once the node confirms it. It only sends the
// delivery if current passes, and ready too if it is set. With ready, it leaves the next check to a
// later Step, because applying the delivery restarts what that check needs.
func (r *Run) converge(ctx context.Context, name string, c Convergence, current func() bool, ready func(ctx context.Context, name string) *NodeWait) *NodeWait {
	wait := func(err error) *NodeWait { return &NodeWait{Node: name, What: name + " " + c.What, Err: err} }
	err := r.check(ctx, name, c)
	if err == nil {
		return nil
	}
	r.mu.Lock()
	at, sent := r.d.m.delivered[deliveryKey(name, c)]
	r.mu.Unlock()
	if sent && time.Since(at) < r.Timeout() {
		return wait(err)
	}
	if ready != nil {
		if w := ready(ctx, name); w != nil {
			return w
		}
	}
	if !current() {
		return wait(ErrConflict)
	}
	if c.Switches && !r.rot.LateSwitch {
		r.mu.Lock()
		r.lateSwitch = true
		r.mu.Unlock()
		return wait(errors.New("the secrets record the late switch before it is sent"))
	}
	if r.rot.Applied {
		r.mu.Lock()
		r.d.m.late = true
		r.d.m.lateSent[deliveryKey(name, c)] = true
		r.mu.Unlock()
	}
	if derr := c.Deliver(ctx, name); derr != nil {
		// The node may still apply a delivery that timed out. Record it as sent, so that it is only
		// repeated after Timeout.
		if errors.Is(derr, context.DeadlineExceeded) || connect.CodeOf(derr) == connect.CodeDeadlineExceeded {
			r.mu.Lock()
			r.d.m.delivered[deliveryKey(name, c)] = time.Now()
			r.mu.Unlock()
		}
		w := wait(flavor.Named(name, derr))
		w.Failed = true
		return w
	}
	r.mu.Lock()
	r.d.m.delivered[deliveryKey(name, c)] = time.Now()
	r.mu.Unlock()
	if ready != nil {
		return wait(err)
	}
	if err = r.check(ctx, name, c); err != nil {
		return wait(err)
	}
	return nil
}

// fence returns the check that a batch of deliveries runs before it sends anything. The check
// passes while the Store still has the version that the Step loaded. It loads the Store only once
// per batch. After a failure, the Run delivers nothing more and the Step fails with staleErr. A
// node thus never receives something issued from secrets that another writer has replaced.
func (r *Run) fence(ctx context.Context) func() bool {
	return sync.OnceValue(func() bool {
		if r.staleErr() != nil {
			return false
		}
		_, version, err := r.store.Load(ctx)
		if err == nil && version != r.version {
			err = fmt.Errorf("delivered nothing more: %w", ErrConflict)
		}
		if err != nil {
			r.mu.Lock()
			r.stale = err
			r.mu.Unlock()
		}
		return err == nil
	})
}

// staleErr returns why the Run stopped delivering, or nil if it did not. The error wraps
// ErrConflict if the Store has another version than the Step loaded. Otherwise it is the error of
// loading the Store.
func (r *Run) staleErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stale
}

// check reads the node's status and checks whether it confirms c.
func (r *Run) check(ctx context.Context, name string, c Convergence) error {
	st, err := r.Status(ctx, name)
	if err != nil {
		return err
	}
	return c.Check(ctx, name, st)
}

// confirmed reports once that the node confirmed c. It uses Already, if set, for a node that the
// Driver sent nothing in this phase, and Done otherwise.
func (r *Run) confirmed(name string, c Convergence) {
	r.mu.Lock()
	_, sent := r.d.m.delivered[deliveryKey(name, c)]
	r.mu.Unlock()
	format := c.Done
	if !sent && c.Already != "" {
		format = c.Already
	}
	if format != "" {
		r.SayOnce("  "+format, name)
	}
}

// wantsLateSwitch reports whether a delivery with Switches was held back until the secrets record
// the late switch.
func (r *Run) wantsLateSwitch() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lateSwitch
}

// hold removes the nodes in waits from the Run's nodes. Their certificates could not be checked
// against their cutoffs yet.
func (r *Run) hold(waits []NodeWait) {
	r.nodes = slices.DeleteFunc(r.nodes, func(n Node) bool {
		return slices.ContainsFunc(waits, func(w NodeWait) bool { return w.Node == n.Name })
	})
}
