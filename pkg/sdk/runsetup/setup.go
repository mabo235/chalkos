package runsetup

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Output receives what run setup reports. Say gets progress, Note gets information for the operator
// that is not a warning, such as a fence that could not be read, and Warn gets warnings. A nil
// callback drops its lines.
type Output struct {
	Say, Note, Warn func(format string, args ...any)
}

func (o Output) say(format string, args ...any) {
	if o.Say != nil {
		o.Say(format, args...)
	}
}

func (o Output) note(format string, args ...any) {
	if o.Note != nil {
		o.Note(format, args...)
	}
}

func (o Output) warn(format string, args ...any) {
	if o.Warn != nil {
		o.Warn(format, args...)
	}
}

// Setup is what a run on a cluster's nodes needs: the nodes, the cluster from the fleet documents,
// the secrets store and the name of the executor.
type Setup struct {
	Nodes   flavor.Nodes
	Cluster *deliver.Cluster
	// Secrets is the cluster's secrets store, or nil if the credentials have none, as with a client
	// file. The error for a stale store refers to it by SecretsName.
	Secrets     *clustersecrets.Secrets
	SecretsName string
	// ClearPending removes names from the cluster's pending revocations in the secrets store, after
	// RunPending ran them. If it is nil or fails, RunPending warns that the store still has these
	// revocations.
	//
	// A rotation or revocation may write the store at the same time. ClearPending must therefore
	// read the store again, and retry after a conflict. A name that is no longer pending is not an
	// error. It may update Secrets to what it wrote, as RunPending does not read Secrets again.
	//
	// ctx is the context of the run and has its token. It may be cancelled by the time the
	// revocations ran. ClearPending should still write, for example with context.WithoutCancel.
	// Otherwise the next command runs the revocations again.
	ClearPending func(ctx context.Context, names []string) error
	// Executor is the name of the run's executor on the nodes, as in engine.Engine.
	Executor string
	Output   Output
}

// TakeRequest returns the request for a token that is higher than the fences of the nodes in read,
// and that raises the nodes in raise. The request is refused if a node has a newer trust generation
// than Secrets.
func (s *Setup) TakeRequest(read, raise []string) engine.TakeRequest {
	r := engine.TakeRequest{Cluster: s.Cluster.Name(), Executor: s.Executor, Read: read, Raise: raise}
	if s.Secrets != nil {
		r.TrustGeneration, r.Secrets = s.Secrets.TrustGeneration, s.SecretsName
	}
	return r
}

// Fence takes the cluster's next token in store with TakeRequest and engine.Take, and returns a ctx
// with the token. It reports the nodes whose fence could not be read or was raised by another
// executor.
//
// A caller that needs a different request can change the result of TakeRequest, then call
// engine.Take and Report itself. A revocation does this to add the catch-up Trust.
func (s *Setup) Fence(ctx context.Context, store engine.Store, read, raise []string) (context.Context, engine.Taken, error) {
	ctx, taken, err := engine.Take(ctx, store, s.Nodes, s.TakeRequest(read, raise))
	if err != nil {
		return ctx, taken, err
	}
	s.reportFences(taken)
	return ctx, taken, nil
}

// Report reports what taking a token found:
//   - Nodes that answered but whose fence could not be read. Their first call may refuse the token.
//   - Nodes whose fence another executor raised, one line per token.
//   - Nodes that lacked the trust bundle of generation and were sent it.
func (s *Setup) Report(taken engine.Taken, generation uint64) {
	s.reportFences(taken)
	if n := len(taken.TrustUpdated); n > 0 {
		s.Output.say("%s %s trust generation %d, which %s lacked", strs.And(taken.TrustUpdated), pick(n == 1, "gets", "get"), generation, pick(n == 1, "it", "they"))
	}
}

// reportFences reports the fences for Report.
func (s *Setup) reportFences(taken engine.Taken) {
	for _, name := range slices.Sorted(maps.Keys(taken.Unread)) {
		s.Output.note("could not read the fence of %s, so the token may not exceed it: %v", name, taken.Unread[name])
	}
	by := map[string][]engine.Observed{}
	for _, o := range taken.Newer {
		key := engine.RecordFence{Cluster: o.Fence.GetCluster(), Generation: o.Fence.GetGeneration()}.String()
		by[key] = append(by[key], o)
	}
	for _, token := range slices.Sorted(maps.Keys(by)) {
		var names []string
		for _, o := range by[token] {
			names = append(names, o.Node)
		}
		f := by[token][0].Fence
		s.Output.note("%s accepted fence %s from %s at %s; this run takes %s",
			strs.And(names), token, cmp.Or(f.GetExecutor(), "an unnamed executor"), f.GetAccepted().AsTime().UTC().Format(time.TimeOnly), taken.Fence)
	}
}

// Started runs after a run was started or resumed. It reports what taking the token found, as
// Report does, and then runs the cluster's pending revocations under the token in ctx.
func (s *Setup) Started(ctx context.Context, taken engine.Taken, generation uint64) {
	s.Report(taken, generation)
	s.RunPending(ctx)
}

// pick returns yes if cond is true, and no otherwise.
func pick(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}
