package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// TakeRequest describes how a command takes its token.
type TakeRequest struct {
	// Cluster is the token's cluster, from the cluster files. If a node's fence belongs to another
	// cluster, Take fails with an *OtherClusterError. If Cluster is empty, as without cluster
	// files, Take uses the cluster of the newest fence on the nodes, else the record's, else
	// "default".
	Cluster string
	// Executor identifies who takes the token, for example "chalkctl/alice@x1#3f9a". A node accepts
	// a generation only from the executor that sent it first, so every command needs its own name.
	Executor string
	// Read are the nodes whose fences the token must exceed. For a run these are all nodes of the
	// cluster, and for a one-off command those it changes. Raise are the nodes that Take raises to
	// the token with NodeService.Fence, which stops their older executors. A one-off leaves it
	// empty, because its own calls raise the nodes they change.
	Read, Raise []string
	// RequireAll refuses an incomplete read or confirmation. A successful
	// run can then rely on the same recorded generation on every raised node.
	RequireAll bool
	// RequireCurrent refuses to supersede a newer fence or another holder
	// of the recorded generation. A node behind a partially raised fence
	// can still catch up on the next attempt.
	RequireCurrent bool
	// Lease, if set, is the executor's lease. Take checks it before it raises the nodes.
	Lease Lease
	// TrustGeneration is the trust generation of the secrets file the command delivers from, and
	// Secrets is the file's name. If a node of Read has a newer generation, another copy of the
	// file was used for a rotation or revocation, and Take fails with a *StaleStoreError. Zero
	// checks nothing, as with a client file, which has no store.
	TrustGeneration uint64
	Secrets         string
	// Trust, if set, is the secrets file's trust bundle, of generation TrustGeneration. Once Take
	// has the token, it gives the bundle to each node of Read that reported an older generation,
	// for example because it missed a revocation. This updates the node's lists before the
	// command's other calls. If a node refuses the bundle, Take fails.
	Trust *nodev1.TrustBundle
}

// Observed is a node's fence as Take read it.
type Observed struct {
	Node  string
	Fence *nodev1.Fence
}

// Taken is the token a command took.
type Taken struct {
	Fence client.Fence
	// Read are the fences that Take read. Newer are those newer than the record's, which another
	// executor raised. Both are in name order.
	Read, Newer []Observed
	// Unread maps nodes of TakeRequest.Read that answered but whose fence could not be read to the
	// reason, for example missing permission. Take leaves them out, as it does nodes that do not
	// answer.
	Unread map[string]error
	// Record is the record as saved with the token, and Version is the version of that save.
	Record  *Record
	Version string
	// TrustUpdated are the nodes that got TakeRequest.Trust from Take, in name order.
	TrustUpdated []string
}

// Take takes the next fencing token for a command on a cluster. The token is one above the record's
// fence and above every fence on the nodes of req.Read. Take saves it as the record's fence and
// raises the nodes of req.Raise to it. It returns ctx with the token, so that every call of the
// command sends it.
//
// Nodes that do not answer are left out and not raised, unless req.RequireAll is set. Their first
// call raises or refuses the token.
//
// If a node has a newer fence by the time Take raises it, or the same generation from another
// executor, Take fails with the node's STALE_FENCE refusal. If two executors read the same fences,
// the first one to raise a node therefore wins. If a node answers but cannot take the token, Take
// fails with its error.
func Take(ctx context.Context, store Store, nodes flavor.Nodes, req TakeRequest) (context.Context, Taken, error) {
	rec, version, err := store.Load(ctx)
	if err != nil {
		return ctx, Taken{}, err
	}
	if rec == nil {
		rec = &Record{APIVersion: APIVersion}
	}
	var t Taken
	generation, cluster, holder := rec.Fence.Generation, "", "the run record"
	var (
		down  map[string]bool
		trust map[string]uint64
	)
	t.Read, down, t.Unread, trust = readFences(ctx, nodes, req.Read)
	if err := CheckTrust(req.TrustGeneration, req.Secrets, trust); err != nil {
		return ctx, Taken{}, err
	}
	if req.RequireAll && len(down) != 0 {
		return ctx, Taken{}, flavor.Named(slices.Sorted(maps.Keys(down))[0], errors.New("could not read the node's fence"))
	}
	if req.Cluster != "" {
		var other []Observed
		for _, o := range t.Read {
			if c := o.Fence.GetCluster(); c != "" && c != req.Cluster {
				other = append(other, o)
			}
		}
		if len(other) > 0 {
			return ctx, Taken{}, &OtherClusterError{Cluster: req.Cluster, Held: other}
		}
	}
	for _, o := range t.Read {
		g := o.Fence.GetGeneration()
		if req.RequireCurrent && (g > rec.Fence.Generation ||
			g == rec.Fence.Generation && g != 0 && o.Fence.GetExecutor() != rec.Fence.Executor) {
			return ctx, Taken{}, fmt.Errorf("%s holds a fence outside the saved run: %w", o.Node, ErrFenced)
		}
		if g > rec.Fence.Generation {
			t.Newer = append(t.Newer, o)
		}
		if g > generation {
			generation, cluster, holder = g, o.Fence.GetCluster(), o.Node
		}
	}
	if generation == math.MaxUint64 {
		return ctx, Taken{}, fmt.Errorf("%s holds fence %s, the last generation, so no newer token is left to take; clear the fence with the console's \"Clear the fence\" action on every node that holds it",
			holder, client.Fence{Cluster: cmp.Or(cluster, rec.Fence.Cluster), Generation: generation})
	}
	cluster = cmp.Or(req.Cluster, cluster, rec.Fence.Cluster, "default")
	t.Fence = client.Fence{Cluster: cluster, Generation: generation + 1, Executor: req.Executor}
	rec.Cluster = cmp.Or(rec.Cluster, cluster)
	rec.Fence = RecordFence{Cluster: cluster, Generation: t.Fence.Generation, Executor: req.Executor}
	if t.Version, err = store.Save(ctx, rec, version); err != nil {
		return ctx, Taken{}, err
	}
	t.Record = rec
	ctx = client.WithFence(ctx, t.Fence)
	if req.Lease != nil {
		if err := checkLease(req.Lease); err != nil {
			return ctx, Taken{}, err
		}
	}
	raise := slices.DeleteFunc(slices.Clone(req.Raise), func(name string) bool { return down[name] })
	if err := raiseFences(ctx, nodes, raise); err != nil {
		return ctx, Taken{}, err
	}
	if err := confirmFences(ctx, nodes, raise, t.Fence, req); err != nil {
		return ctx, Taken{}, err
	}
	if req.Trust != nil {
		if t.TrustUpdated, err = updateTrust(ctx, nodes, trust, req.Trust); err != nil {
			return ctx, Taken{}, err
		}
	}
	return ctx, t, nil
}

// CheckTrust returns a *StaleStoreError if a node has a newer trust generation than store, the
// generation of the secrets file named file. held maps nodes to their generations. A store of
// generation zero passes, because a client file has none.
func CheckTrust(store uint64, file string, held map[string]uint64) error {
	if store == 0 {
		return nil
	}
	e := &StaleStoreError{Store: store, File: file}
	for _, name := range slices.Sorted(maps.Keys(held)) {
		switch g := held[name]; {
		case g > e.Highest:
			e.Highest, e.Holders = g, []string{name}
		case g == e.Highest:
			e.Holders = append(e.Holders, name)
		}
	}
	if e.Highest <= e.Store {
		return nil
	}
	return e
}

// StaleStoreError refuses a command because nodes have a newer trust generation than the secrets
// file. Another copy of the file was used for a rotation or revocation.
type StaleStoreError struct {
	Store, Highest uint64
	// Holders are the nodes with the generation Highest, in name order.
	Holders []string
	File    string
}

func (e *StaleStoreError) Error() string {
	hold := "hold"
	if len(e.Holders) == 1 {
		hold = "holds"
	}
	return fmt.Sprintf("the secrets file is stale: trust generation %d is older than %d, which %s %s. A rotation or revocation finished with a newer copy of %s; use that copy. Nothing was delivered",
		e.Store, e.Highest, strs.And(e.Holders), hold, cmp.Or(e.File, "the secrets file"))
}

// OtherClusterError is returned by Take for nodes whose fence belongs to another cluster. Either
// their addresses reach another cluster's nodes, or the nodes moved to this cluster without a
// reinstall.
type OtherClusterError struct {
	Cluster string
	// Held are those nodes with their fences, in name order.
	Held []Observed
}

func (e *OtherClusterError) Error() string {
	var held []string
	for _, o := range e.Held {
		held = append(held, fmt.Sprintf("%s holds fence %s", o.Node, RecordFence{Cluster: o.Fence.GetCluster(), Generation: o.Fence.GetGeneration()}))
	}
	return fmt.Sprintf("%s of another cluster than %s; a node that moves to another cluster is reinstalled first, or its fence is cleared with the console's \"Clear the fence\" action",
		strings.Join(held, ", "), e.Cluster)
}

// TakenOverError means that a node had a newer fence when Take read it back after raising it.
// Another executor took over in the meantime.
type TakenOverError struct {
	Node     string
	Accepted RecordFence
}

func (e *TakenOverError) Error() string {
	return fmt.Sprintf("%s accepted fence %s after this run raised it", e.Node, e.Accepted)
}

// Is makes a TakenOverError match ErrFenced.
func (e *TakenOverError) Is(target error) bool { return target == ErrFenced }

// confirmFences reads back the fence of each node of names after Take raised it. This is needed
// because a Fence call that timed out may or may not have reached the node.
//
// A node that still has an older fence, or none, is raised once more and read again. A node with a
// newer fence ends Take with a TakenOverError. Nodes that do not answer are left out, as in
// readFences, because their first call raises or refuses the token. With req.RequireAll they fail
// Take instead.
//
// The trust generations are checked against req's store again, because a trust update may have
// arrived between Take's first read and the raise.
func confirmFences(ctx context.Context, nodes flavor.Nodes, names []string, token client.Fence, req TakeRequest) error {
	behind, err := checkFences(ctx, nodes, names, token, req)
	if err != nil || len(behind) == 0 {
		return err
	}
	if err := raiseFences(ctx, nodes, nodesOf(behind)); err != nil {
		return err
	}
	behind, err = checkFences(ctx, nodes, nodesOf(behind), token, req)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range behind {
		raised := RecordFence{Cluster: token.Cluster, Generation: token.Generation}
		if o.Fence == nil {
			errs = append(errs, fmt.Errorf("%s holds no fence after this run raised it to %s", o.Node, raised))
			continue
		}
		errs = append(errs, fmt.Errorf("%s holds fence %s from %s after this run raised it to %s", o.Node,
			RecordFence{Cluster: o.Fence.GetCluster(), Generation: o.Fence.GetGeneration()},
			cmp.Or(o.Fence.GetExecutor(), "an unnamed executor"), raised))
	}
	return errors.Join(errs...)
}

// checkFences reads the fences of the nodes in list and returns those older than token. A node that
// answers without a fence is included with a nil Fence, because chalkd always keeps a fence it
// accepted. A node that does not answer is left out.
//
// It fails with a TakenOverError if a node has a newer fence, or the token's generation from
// another executor. It also fails if a node has a newer trust generation than req's store.
func checkFences(ctx context.Context, nodes flavor.Nodes, list []string, token client.Fence, req TakeRequest) ([]Observed, error) {
	read, down, unread, trust := readFences(ctx, nodes, list)
	if err := CheckTrust(req.TrustGeneration, req.Secrets, trust); err != nil {
		return nil, err
	}
	var behind []Observed
	for _, name := range list {
		if req.RequireAll && down[name] {
			return nil, flavor.Named(name, errors.New("could not confirm the node's fence"))
		}
		if !down[name] && !slices.ContainsFunc(read, func(o Observed) bool { return o.Node == name }) {
			behind = append(behind, Observed{Node: name})
		}
	}
	for _, o := range read {
		g, ex := o.Fence.GetGeneration(), o.Fence.GetExecutor()
		switch {
		case g > token.Generation || g == token.Generation && ex != token.Executor:
			return nil, &TakenOverError{Node: o.Node, Accepted: RecordFence{Cluster: o.Fence.GetCluster(), Generation: g}}
		case g < token.Generation:
			behind = append(behind, o)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		return nil, fmt.Errorf("%s: reading the fence back: %w", name, unread[name])
	}
	slices.SortFunc(behind, func(a, b Observed) int { return cmp.Compare(a.Node, b.Node) })
	return behind, nil
}

// nodesOf returns the names of the nodes in os.
func nodesOf(os []Observed) []string {
	var names []string
	for _, o := range os {
		names = append(names, o.Node)
	}
	return names
}

// Seed returns ctx with the fence of rec, without taking a new generation. An install uses it to
// give the new node the cluster's current token. The token's executor is the one in the record, or
// executor if the record has none. Without a record or a fence in it, ctx is returned unchanged.
// Seed takes no run lock, so nodes of a cluster can be installed in parallel.
func Seed(ctx context.Context, rec *Record, executor string) context.Context {
	if rec == nil || rec.Fence.Generation == 0 {
		return ctx
	}
	return client.WithFence(ctx, client.Fence{Cluster: rec.Fence.Cluster, Generation: rec.Fence.Generation, Executor: cmp.Or(rec.Fence.Executor, executor)})
}

// NewestFence returns the newest fence of cluster on the nodes of names, and the node that has it.
// ok is false if no node that answered has a fence of cluster. Nodes that do not answer are left
// out.
func NewestFence(ctx context.Context, nodes flavor.Nodes, names []string, cluster string) (newest Observed, ok bool) {
	all, _, _, _ := readFences(ctx, nodes, names)
	for _, o := range all {
		if o.Fence.GetCluster() == cluster && o.Fence.GetGeneration() > newest.Fence.GetGeneration() {
			newest, ok = o, true
		}
	}
	return newest, ok
}

// fenceCallTimeout limits each call that reads or raises a node's fence. A node that accepts
// connections but does not answer then delays a command only briefly, and not for
// client.CallTimeout.
const fenceCallTimeout = 10 * time.Second

// readFences reads the fence of each node of names in parallel and returns the results in name
// order. Nodes without a fence are left out of all.
//
//   - down has the nodes that did not answer or whose read failed.
//   - unread has those of them that did answer, with the error, for example a node whose status
//     reports that its fence section cannot be read.
//   - trust has the trust generations from the same status calls. Nodes that report none are left
//     out.
func readFences(ctx context.Context, nodes flavor.Nodes, names []string) (all []Observed, down map[string]bool, unread map[string]error, trust map[string]uint64) {
	found := make([]*nodev1.Fence, len(names))
	generations := make([]uint64, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, fenceCallTimeout)
			defer cancel()
			errs[i] = nodes.Call(ctx, name, func(conn *client.Conn) error {
				st, err := conn.Status(ctx, &nodev1.StatusRequest{})
				if err != nil {
					return err
				}
				// The status reports the trust generation separately from the fence. A node whose
				// fence cannot be read therefore still counts against a stale store.
				generations[i] = st.GetTrustState().GetGeneration()
				for _, e := range st.GetErrors() {
					if e.GetSection() == "fence" {
						return fmt.Errorf("reading the fence: %s", e.GetMessage())
					}
				}
				found[i] = st.GetFence()
				return nil
			})
		})
	}
	wg.Wait()
	down, trust = map[string]bool{}, map[string]uint64{}
	for i, name := range names {
		if generations[i] != 0 {
			trust[name] = generations[i]
		}
		if errs[i] != nil {
			down[name] = true
			if answered(errs[i]) {
				if unread == nil {
					unread = map[string]error{}
				}
				unread[name] = errs[i]
			}
		}
		if found[i] != nil {
			all = append(all, Observed{Node: name, Fence: found[i]})
		}
	}
	slices.SortFunc(all, func(a, b Observed) int { return cmp.Compare(a.Node, b.Node) })
	return all, down, unread, trust
}

// updateTrust gives bundle to each node whose trust generation, as given in held, is older than the
// bundle's. It does so in parallel and returns the nodes that took it, in name order. Nodes that do
// not answer are left out. A node that refuses the bundle makes updateTrust fail.
func updateTrust(ctx context.Context, nodes flavor.Nodes, held map[string]uint64, bundle *nodev1.TrustBundle) ([]string, error) {
	var behind []string
	for _, name := range slices.Sorted(maps.Keys(held)) {
		if held[name] < bundle.GetGeneration() {
			behind = append(behind, name)
		}
	}
	errs := make([]error, len(behind))
	took := make([]bool, len(behind))
	var wg sync.WaitGroup
	for i, name := range behind {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, fenceCallTimeout)
			defer cancel()
			err := nodes.Call(ctx, name, func(conn *client.Conn) error {
				_, err := conn.UpdateTrust(ctx, &nodev1.UpdateTrustRequest{Trust: bundle})
				return err
			})
			switch {
			case err == nil:
				took[i] = true
			case answered(err):
				errs[i] = fmt.Errorf("%s holds trust generation %d and refused the secrets file's %d: %w", name, held[name], bundle.GetGeneration(), err)
			}
		})
	}
	wg.Wait()
	var updated []string
	for i, name := range behind {
		if took[i] {
			updated = append(updated, name)
		}
	}
	return updated, errors.Join(errs...)
}

// answered reports whether err came from something other than a node that could not be reached or
// did not answer in time. Examples are a refusal of the credentials and a node that chalkctl could
// not address.
func answered(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return false
	}
	return true
}

// raiseFences raises each node of names to ctx's fence with NodeService.Fence, in parallel. It
// fails with the STALE_FENCE refusal of a node that has a newer fence, or the same generation from
// another executor. This error takes precedence. It also fails if a node answers with another
// error, because that node would still accept the previous executor. Nodes that do not answer are
// left out.
func raiseFences(ctx context.Context, nodes flavor.Nodes, names []string) error {
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, fenceCallTimeout)
			defer cancel()
			err := nodes.Call(ctx, name, func(conn *client.Conn) error {
				_, err := conn.Fence(ctx, &nodev1.FenceRequest{})
				return err
			})
			if err != nil && answered(err) {
				errs[i] = err
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if client.IsReason(err, reason.StaleFence) {
			return err
		}
	}
	return errors.Join(errs...)
}

// ErrFenced means that a newer executor's fence stopped the run. The returned error also wraps the
// node's STALE_FENCE refusal.
var ErrFenced = errors.New("another run took over the cluster")

// Fenced reports whether err is or wraps a node's STALE_FENCE refusal, and returns the token the
// node accepted, for example "lab/44". It also finds a refusal that is joined with another node's
// error.
func Fenced(err error) (accepted string, ok bool) {
	if err == nil {
		return "", false
	}
	if t, ok := errors.AsType[*TakenOverError](err); ok {
		return t.Accepted.String(), true
	}
	if r, md := client.ReasonOf(err); r == reason.StaleFence {
		return md["accepted"], true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return Fenced(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if accepted, ok := Fenced(e); ok {
				return accepted, true
			}
		}
	}
	return "", false
}
