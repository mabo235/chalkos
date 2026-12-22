// Package revocation changes a cluster's revocation lists. chalkctl node revoke, unrevoke,
// prune-revoked and remove use it, and so do the controller's Operations.
//
// A change takes a token of the cluster, runs its pending revocations and writes the lists into the
// store. It then runs the flavor's revoke hooks and pushes the new trust to every node. Each step
// is a separate call, so that an executor can record what it is about to write before it writes it.
package revocation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// ErrUnchanged is returned by a function passed to Lists when there is nothing to write.
var ErrUnchanged = errors.New("the lists are unchanged")

// Change is a change of one cluster's lists.
type Change struct {
	// Secrets are the cluster's secrets. Each write updates them.
	Secrets *clustersecrets.Secrets
	// Update reads the store again, applies change to its secrets and writes them. If change
	// returns ErrUnchanged, it writes nothing. It returns the secrets as written or as read. If
	// another writer causes a conflict, it retries.
	Update func(ctx context.Context, change func(*clustersecrets.Secrets) error) (clustersecrets.Secrets, error)
	// Setup reaches the cluster's nodes and provides its documents and the bundle of its images.
	// Its Secrets must be the same pointer as Secrets, so that pending revocations and trust
	// bundles follow the change. Setup is nil without cluster documents, for example when chalkctl
	// only has a secrets file. The change then takes no token, runs no hooks and pushes nothing.
	Setup *runsetup.Setup
	// Store is the cluster's run store, where the token is recorded. Lease, when set, is the
	// executor's lease on the cluster. Take checks it before it raises the nodes' fences.
	Store engine.Store
	Lease engine.Lease

	ctx   context.Context
	fence client.Fence
}

// Fence takes a token of the cluster and raises every node that answers to it. It refuses a store
// older than the nodes' trust before anything changes. It also sends the trust bundle to nodes that
// missed it.
func (c *Change) Fence(ctx context.Context) error {
	if c.Setup == nil {
		return nil
	}
	st := c.Setup
	names := st.Cluster.NodeNames()
	req := st.TakeRequest(names, names)
	req.Lease, req.Trust = c.Lease, st.CatchUpTrust()
	cctx, taken, err := engine.Take(ctx, c.Store, st.Nodes, req)
	if err != nil {
		return fmt.Errorf("cluster %s: %w", st.Cluster.Name(), err)
	}
	st.Report(taken, c.Secrets.TrustGeneration)
	c.ctx, c.fence = cctx, taken.Fence
	return nil
}

// Context returns ctx with the token that Fence took. Before Fence it returns ctx unchanged.
func (c *Change) Context(ctx context.Context) context.Context {
	if c.ctx == nil {
		return ctx
	}
	return client.WithFence(ctx, c.fence)
}

// Token returns the token that Fence took, and whether it took one.
func (c *Change) Token() (client.Fence, bool) { return c.fence, c.ctx != nil }

// RunPending runs the cluster's pending revocations under its token, and removes those that succeed
// from the store.
func (c *Change) RunPending(ctx context.Context) {
	if c.Setup == nil {
		return
	}
	c.Setup.ClearPending = func(_ context.Context, names []string) error {
		_, err := c.update(context.WithoutCancel(ctx), func(s *clustersecrets.Secrets) error {
			changed := false
			for _, n := range names {
				changed = s.ClearPending(n) || changed
			}
			if !changed {
				return ErrUnchanged
			}
			return nil
		})
		if errors.Is(err, ErrUnchanged) {
			return nil
		}
		return err
	}
	c.Setup.RunPending(c.Context(ctx))
}

// Lists applies change to the lists in the store and returns the trust generation from before. If
// change returns ErrUnchanged, nothing is written and Lists returns that error.
func (c *Change) Lists(ctx context.Context, change func(*clustersecrets.Secrets) error) (from uint64, err error) {
	from = c.Secrets.TrustGeneration
	_, err = c.update(ctx, func(s *clustersecrets.Secrets) error {
		from = s.TrustGeneration
		return change(s)
	})
	return from, err
}

// update applies change through Update. It then sets c.Secrets to the secrets that were written or
// read.
func (c *Change) update(ctx context.Context, change func(*clustersecrets.Secrets) error) (clustersecrets.Secrets, error) {
	s, err := c.Update(ctx, change)
	if err == nil || errors.Is(err, ErrUnchanged) {
		*c.Secrets = s
	}
	return s, err
}

// Listed reports whether the cluster's documents declare name as a node.
func (c *Change) Listed(name string) bool {
	return c.Setup != nil && !c.Setup.Cluster.Partial() && c.Setup.Cluster.Fleet().Pool(name) != nil
}

// Entry runs the revoke phase of the cluster's flavor for the revocation of name, under the token.
// retired says that the name is retired and has no cutoff. If the phase fails, Entry warns, records
// the revocation as pending in the store and returns pending. The cluster's next command then runs
// it again. Entry does nothing for a name that the cluster documents do not list.
func (c *Change) Entry(ctx context.Context, name string, retired bool) (pending bool, err error) {
	if !c.Listed(name) {
		return false, nil
	}
	st := c.Setup
	err = st.RevokeEntry(c.Context(ctx), *c.Secrets, name, retired)
	if err == nil {
		return false, nil
	}
	if warn := st.Output.Warn; warn != nil {
		warn("cluster %s (%s): %v; the revocation is pending, and the cluster's next command runs it again", st.Cluster.Name(), st.Cluster.Fleet().Spec.Flavor, err)
	}
	_, err = c.update(context.WithoutCancel(ctx), func(s *clustersecrets.Secrets) error {
		s.RecordPending([]clustersecrets.PendingRevocation{{Name: name, Retired: retired}}, time.Now())
		return nil
	})
	return true, err
}

// RemovePhase runs the remove phase of the cluster's flavor for the node name, under the token. run
// is the run ID. chalkd keeps the result of each action by run and step, so repeating a run does
// not repeat actions that already answered. RemovePhase does nothing if the images declare no
// remove actions.
func (c *Change) RemovePhase(ctx context.Context, name, run string) error {
	if c.Setup == nil {
		return nil
	}
	b, err := c.Setup.Cluster.Bundle()
	if err != nil {
		return err
	}
	if b == nil || b.Descriptor == nil || len(b.Descriptor.Phases["remove"].Actions) == 0 {
		return nil
	}
	return c.Setup.RunActions(c.Context(ctx), b, "remove", run, orchestration.PlaceStep, name, nil)
}

// Push sends every node of the cluster its trust bundle, under the token. It does nothing if the
// trust generation is still from. It asks every node before it reports a failed push or a refused
// bundle.
func (c *Change) Push(ctx context.Context, from uint64) (runsetup.PushReport, error) {
	if c.Setup == nil || c.Secrets.TrustGeneration == from {
		return runsetup.PushReport{}, nil
	}
	st := c.Setup
	rep, err := runsetup.PushTrust(c.Context(ctx), st.Nodes, *c.Secrets, st.Cluster.NodeNames())
	if err != nil {
		return rep, fmt.Errorf("cluster %s: %w", st.Cluster.Name(), err)
	}
	slices.Sort(rep.Pushed)
	return rep, rep.Refused()
}
