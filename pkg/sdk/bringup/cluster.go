package bringup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/phase"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// Cluster is the bring-up of a cluster of cluster files. chalkctl config apply runs it before it
// delivers config. The recorded bootstrap and the materials come from the cluster's secrets store,
// and each node's materials are cut by the declarations of its image. The run takes a token above
// every node's fence.
type Cluster struct {
	// Setup is the cluster's run setup. The bring-up uses its nodes, its cluster files, its secrets
	// store and the executor that takes the token. Setup.Output.Say is used when Say is nil.
	// ClearPending is not used.
	Setup *runsetup.Setup
	// RequireAllFences requires every node to acknowledge the fence before bring-up.
	RequireAllFences bool
	// RequireCurrentFence refuses to take over from a writer ahead of the store.
	RequireCurrentFence bool
	// Record records in the secrets store that the cluster was bootstrapped with this ID. Run
	// refuses a nil Record.
	//
	// ctx belongs to the run, carries its token and may be cancelled after the bootstrap. Record
	// should write anyway, for example with context.WithoutCancel. Otherwise the next bring-up
	// finds an initialized cluster without a record and bootstraps it again.
	//
	// Record should read the store again before it writes, and retry if another writer changed the
	// store in between. clustersecrets.Secrets.SetInitialized changes nothing for an ID that is
	// already recorded.
	//
	// Record should also update Setup.Secrets to what it wrote, because the materials of the nodes
	// that join later are cut from Setup.Secrets.
	Record func(ctx context.Context, id string) error
	// Poll is the time between two checks of a node that is joining or does not answer yet.
	// DefaultPoll is used when it is not positive.
	Poll time.Duration
	// Say receives each progress line. If nil, Setup.Output.Say is used, if set.
	Say func(format string, args ...any)
	// OnJoined, if set, is called once per bring-up for each node whose joined expression holds.
	// For the node that bootstrapped the cluster, it is called when the bootstrap has answered.
	OnJoined func(ctx context.Context, node string)
	// Await lists nodes that already have materials but still need to be reported as joined, for
	// example because an earlier bring-up stopped before reporting them. The bring-up waits for
	// them after the nodes without materials have joined. Unknown names are ignored.
	Await []string
}

// DefaultPoll is the Poll of a Cluster that does not set one.
const DefaultPoll = 3 * time.Second

// ErrNoBundle means that the orchestration bundle of the cluster's images cannot be read. It wraps
// the cause. Run then takes no token and calls no node. chalkctl continues with the delivery, which
// reads each node's image and reports what is wrong with it.
var ErrNoBundle = errors.New("the orchestration bundle of the cluster's images cannot be read")

// Run brings the cluster up with the bundle of its nodes' images, under a token over every node
// that it takes in store. It does nothing and takes no token for a partial cluster, for one without
// a secrets store and for one whose descriptor declares no bootstrap. If the images' bundle cannot
// be read, it returns ErrNoBundle, also without taking a token.
func (c Cluster) Run(ctx context.Context, store engine.Store) error {
	s := c.Setup
	if s.Cluster.Partial() || s.Secrets == nil {
		return nil
	}
	b, err := s.Cluster.Bundle()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoBundle, err)
	}
	if b == nil || b.Descriptor == nil || b.Descriptor.Bootstrap == nil {
		return nil
	}
	if c.Record == nil {
		return errors.New("bringup.Cluster has no Record to record the cluster's bootstrap with")
	}
	if c.Poll <= 0 {
		c.Poll = DefaultPoll
	}
	if c.Say == nil {
		c.Say = s.Output.Say
	}
	all := s.Cluster.NodeNames()
	req := s.TakeRequest(all, all)
	req.RequireAll = c.RequireAllFences
	req.RequireCurrent = c.RequireCurrentFence
	ctx, _, err = engine.Take(ctx, store, s.Nodes, req)
	if err != nil {
		return err
	}
	name := s.Cluster.Name()
	r := Request{
		Bundle: b, Cluster: name, Initialized: s.Secrets.Initialized, Call: s.Nodes.Call, Poll: c.Poll, Say: c.Say,
		DeliverMaterials: c.deliverMaterials, Record: c.Record, OnJoined: c.OnJoined, Await: c.Await,
		Endpoints: func(ctx context.Context, names []string) error {
			return joinEndpoints(ctx, s.Cluster, names, c.say)
		},
	}
	for _, n := range all {
		docs, err := s.Cluster.Documents(n)
		if err != nil {
			return err
		}
		r.Nodes = append(r.Nodes, phase.Node{Name: n, Documents: docs})
	}
	return Run(ctx, r)
}

func (c Cluster) say(format string, args ...any) {
	if c.Say != nil {
		c.Say(format, args...)
	}
}

// deliverMaterials cuts the node's materials from the secrets store, by the declarations of its
// image, and sends them.
func (c Cluster) deliverMaterials(ctx context.Context, name string) error {
	s := c.Setup
	ct, err := s.Cluster.ImageContract(name)
	if err != nil {
		return err
	}
	d, err := ct.Declarations()
	if err != nil {
		return err
	}
	docs, err := s.Cluster.Documents(name)
	if err != nil {
		return err
	}
	comp, err := s.Cluster.Descriptor(name)
	if err != nil {
		return err
	}
	secrets := *s.Secrets
	cut, err := sdkmaterials.For(s.Cluster.Flavors(), comp, secrets, d, name, docs, time.Now())
	if err != nil || cut == nil {
		return err
	}
	return s.Nodes.Call(ctx, name, func(conn *client.Conn) error {
		_, err := conn.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Materials: cut})
		return err
	})
}

// joinEndpoints checks the cluster's Endpoint documents with the given names. Every port of every
// address must answer TCP and TLS. It reports each endpoint that answers.
func joinEndpoints(ctx context.Context, c *deliver.Cluster, names []string, say func(format string, args ...any)) error {
	all, err := ClusterEndpoints(c)
	if err != nil {
		return err
	}
	var named []Endpoint
	for _, n := range names {
		i := slices.IndexFunc(all, func(e Endpoint) bool { return e.Name == n })
		if i < 0 {
			return fmt.Errorf("join.endpoints names %s, which no Endpoint document of cluster %s is", n, c.Name())
		}
		named = append(named, all[i])
	}
	var failed []string
	for _, ch := range CheckEndpoints(ctx, c.Name(), named) {
		if !ch.OK() {
			failed = append(failed, fmt.Sprintf("%s %s:%d (%s): TCP %s, TLS %s", ch.Endpoint, ch.Address, ch.Port, ch.PortName, ch.TCP, ch.TLS))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("cluster %s: an endpoint does not answer, so no node joins yet: %s", c.Name(), strings.Join(failed, "; "))
	}
	for _, e := range named {
		say("endpoint  %s answers", e.Name)
	}
	return nil
}
