// Package bringup brings a cluster up as the descriptor of its images declares. If the secrets file
// does not record the cluster as initialized, it bootstraps the cluster on one node. Otherwise it
// checks the recorded ID against the one the nodes report. Then every node without materials joins,
// wave by wave, and each joined node is reported.
//
// Cluster runs a bring-up for a cluster of cluster files. It cuts the materials from the cluster's
// secrets store and checks the endpoints in its Endpoint documents. chalkctl config apply and the
// chalkos controller both use it. Orchestration tests run Run against fake nodes.
package bringup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/hookcall"
	"github.com/chalkos-dev/chalkos/pkg/sdk/phase"
)

// Request is a bring-up of a cluster.
type Request struct {
	// Bundle is the descriptor and hooks of the cluster's images. The descriptor declares bootstrap
	// and join.
	Bundle *orchestration.Bundle
	// Cluster is the cluster's name. Nodes are its nodes in name order, with their desired
	// documents.
	Cluster string
	Nodes   []phase.Node
	// Initialized is the bootstrap recorded in the secrets file, or nil before the bootstrap.
	Initialized *clustersecrets.Initialized
	// Call runs fn on a connection to the node, under the fence that ctx carries. Its error names
	// the node.
	Call func(ctx context.Context, node string, fn func(conn *client.Conn) error) error
	// DeliverMaterials sends the node its materials, cut from the secrets.
	DeliverMaterials func(ctx context.Context, node string) error
	// Endpoints checks that the named Endpoint documents' endpoints answer. If nil, none are
	// checked.
	Endpoints func(ctx context.Context, names []string) error
	// Record records in the secrets file that the cluster was bootstrapped with this ID.
	Record func(ctx context.Context, id string) error
	// Poll is the time between two checks of a joining node.
	Poll time.Duration
	// Say, if set, receives each progress line.
	Say func(format string, args ...any)
	// OnJoined, if set, is called once per bring-up for each node whose joined expression holds.
	// For the node that bootstrapped the cluster, it is called when the bootstrap has answered.
	OnJoined func(ctx context.Context, node string)
	// Await lists nodes that already have materials but still need to be reported as joined, for
	// example because an earlier bring-up stopped before reporting them. The bring-up waits for
	// them after the nodes without materials have joined. Unknown names are ignored.
	Await []string
}

// run is the state of one bring-up.
type run struct {
	Request
	comp  *orchestration.Compiled
	d     *orchestration.Descriptor
	nodes map[string]map[string]any
	names []string
	// reported holds the nodes already reported to OnJoined in this bring-up.
	reported map[string]bool
}

// Run brings the cluster up. It bootstraps a cluster that is not initialized, or else checks the
// cluster's ID, and then runs the joins. It does nothing if the descriptor has no bootstrap.
func Run(ctx context.Context, r Request) error {
	if r.Bundle == nil || r.Bundle.Descriptor == nil || r.Bundle.Descriptor.Bootstrap == nil {
		return nil
	}
	comp, err := orchestration.Compile(r.Bundle)
	if err != nil {
		return err
	}
	u := &run{Request: r, comp: comp, d: r.Bundle.Descriptor, nodes: map[string]map[string]any{}, reported: map[string]bool{}}
	for _, n := range r.Nodes {
		node := orchestration.DeclaredNode(u.d.Flavor, n.Name, n.Documents)
		node["role"] = comp.DeclaredRoles(node)
		u.nodes[n.Name] = node
		u.names = append(u.names, n.Name)
	}
	if r.Initialized == nil {
		if err := u.bootstrap(ctx); err != nil {
			return err
		}
	} else if err := u.checkID(ctx, *r.Initialized); err != nil {
		return err
	}
	return u.join(ctx)
}

func (u *run) say(format string, args ...any) {
	if u.Say != nil {
		u.Say(format, args...)
	}
}

// joined reports that the node joined, unless this bring-up already reported it.
func (u *run) joined(ctx context.Context, name string) {
	if u.reported[name] {
		return
	}
	u.reported[name] = true
	u.say("join %s: joined", name)
	if u.OnJoined != nil {
		u.OnJoined(ctx, name)
	}
}

// cluster returns the cluster variable for the descriptor's expressions.
func (u *run) cluster() map[string]any {
	var list []any
	for _, name := range u.names {
		list = append(list, u.nodes[name])
	}
	return map[string]any{"name": u.Cluster, "nodes": list}
}

// vars returns the variables for an expression about the node, which is both node and target.
func (u *run) vars(name string) map[string]any {
	n := u.nodes[name]
	return map[string]any{"node": n, "target": n, "role": n["role"], "cluster": u.cluster(), "flags": orchestration.FlagDefaults(u.d)}
}

// bootstrap initializes the cluster on the first node, by name, that bootstrap.select matches. It
// delivers the node's materials first, and finally records the ID that clusterId evaluates to.
func (u *run) bootstrap(ctx context.Context) error {
	bs := u.d.Bootstrap
	first := ""
	for _, name := range u.names {
		ok, err := u.comp.Bool(orchestration.PlaceBootstrap, bs.Select, u.vars(name))
		if err != nil {
			return fmt.Errorf("bootstrap.select of %s: %w", name, err)
		}
		if ok {
			first = name
			break
		}
	}
	if first == "" {
		return fmt.Errorf("cluster %s: no node is one bootstrap's select %q takes, so none can initialize the cluster", u.Cluster, bs.Select)
	}
	u.say("bootstrap %s on %s", u.Cluster, first)
	if err := u.deliver(ctx, first); err != nil {
		return err
	}
	r := &phase.Runner{Compiled: u.comp, Cluster: u.Cluster, Run: "bootstrap-" + u.Cluster, Nodes: u.Nodes, Call: u.Call,
		Say: func(format string, args ...any) { u.say("  "+format, args...) }}
	err := r.Actions(ctx, "bootstrap", orchestration.PlaceBootstrap, bs.Actions, first, nil)
	if denied, ok := errors.AsType[*hookcall.Denied](err); ok && denied.Done(bs.Done) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("the bootstrap of cluster %s on %s stopped: %w", u.Cluster, first, err)
	}
	vars := u.vars(first)
	vars["steps"] = r.Steps
	v, err := u.comp.Eval(orchestration.PlaceBootstrap, bs.ClusterID, vars)
	if err != nil {
		return fmt.Errorf("bootstrap.clusterId: %w", err)
	}
	id, _ := v.(string)
	if err := u.Record(ctx, id); err != nil {
		return err
	}
	u.say("  store     %s initialized, cluster ID %s", u.Cluster, id)
	u.reported[first] = true
	if u.OnJoined != nil {
		u.OnJoined(ctx, first)
	}
	return nil
}

// checkID compares the recorded ID with the ID that clusterIdOf evaluates to on the first node that
// reports one. If no node reports an ID, the bring-up stops. Without clusterIdOf nothing is
// checked.
func (u *run) checkID(ctx context.Context, init clustersecrets.Initialized) error {
	expr := u.d.Bootstrap.ClusterIDOf
	if expr == "" {
		return nil
	}
	var unanswered []string
	for _, name := range u.names {
		node, err := u.status(ctx, name)
		if err != nil {
			unanswered = append(unanswered, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		v, err := u.comp.Eval(orchestration.PlaceJoined, expr, map[string]any{"node": node, "role": node["role"]})
		if err != nil {
			return fmt.Errorf("bootstrap.clusterIdOf of %s: %w", name, err)
		}
		switch id, _ := v.(string); {
		case id != "" && id != init.ID:
			return fmt.Errorf("cluster %s: %s reports the cluster ID %s, but the secrets file records %s, initialized at %s: the cluster was created again behind the secrets file's back",
				u.Cluster, name, id, init.ID, init.At.UTC().Format(time.RFC3339))
		case id != "":
			return nil
		}
	}
	return fmt.Errorf("cluster %s: no node reports its cluster ID (%s), but the secrets file records it as initialized at %s (cluster ID %s). chalkctl never bootstraps an initialized cluster again. Bring a node back, or restore the cluster from a backup",
		u.Cluster, strings.Join(unanswered, "; "), init.At.UTC().Format(time.RFC3339), init.ID)
}

// join makes the nodes without materials join, in the waves of join.order. Before each wave, the
// endpoints in join.endpoints must answer. The wave then runs in batches of at most maxParallel
// nodes: each node of a batch gets its materials, and the next batch starts once joined holds for
// all of them. Each node must join within the timeout.
//
// After the waves, join waits for the nodes of Await that already had materials, with the same
// timeout. They come last because such a node may only be able to join once another node has its
// materials.
func (u *run) join(ctx context.Context) error {
	j := u.d.Join
	var joining []string
	for _, name := range u.names {
		var st *nodev1.StatusResponse
		if err := u.reach(ctx, name, func() error {
			return u.Call(ctx, name, func(conn *client.Conn) error {
				var err error
				st, err = conn.Status(ctx, &nodev1.StatusRequest{})
				return err
			})
		}); err != nil {
			return err
		}
		if st.GetMaterials() == nil {
			joining = append(joining, name)
		}
	}
	timeout := u.joinTimeout()
	pending := slices.Clone(joining)
	for i, w := range j.Order {
		var wave []string
		for _, name := range joining {
			vars := u.vars(name)
			vars["change"] = map[string]any{"image": false, "documents": []any{}, u.d.Flavor: map[string]any{}}
			ok, err := u.comp.Bool(orchestration.PlaceOrder, w.Select, vars)
			if err != nil {
				return fmt.Errorf("join.order[%d].select of %s: %w", i, name, err)
			}
			if ok {
				wave = append(wave, name)
			}
		}
		joining = slices.DeleteFunc(joining, func(n string) bool { return slices.Contains(wave, n) })
		if len(wave) == 0 {
			continue
		}
		if err := u.endpoints(ctx); err != nil {
			return err
		}
		parallel := max(w.MaxParallel, 1)
		for len(wave) > 0 {
			batch := wave[:min(parallel, len(wave))]
			wave = wave[len(batch):]
			for _, name := range batch {
				if err := u.deliver(ctx, name); err != nil {
					return err
				}
			}
			for _, name := range batch {
				if err := u.waitJoined(ctx, name, timeout); err != nil {
					return err
				}
				u.joined(ctx, name)
			}
		}
	}
	for _, name := range u.Await {
		if u.reported[name] || slices.Contains(pending, name) || !slices.Contains(u.names, name) {
			continue
		}
		if err := u.waitJoined(ctx, name, timeout); err != nil {
			return err
		}
		u.joined(ctx, name)
	}
	return nil
}

// endpoints checks the endpoints that join.endpoints evaluates to.
func (u *run) endpoints(ctx context.Context) error {
	expr := u.d.Join.Endpoints
	if expr == "" || u.Endpoints == nil {
		return nil
	}
	v, err := u.comp.Eval(orchestration.PlaceEndpoints, expr, map[string]any{"cluster": u.cluster()})
	if err != nil {
		return fmt.Errorf("join.endpoints: %w", err)
	}
	var names []string
	for _, n := range v.([]any) {
		names = append(names, fmt.Sprint(n))
	}
	return u.Endpoints(ctx, names)
}

// waitJoined polls the node until joined holds for it, for at most timeout. An answer that arrives
// after the deadline does not count.
func (u *run) waitJoined(ctx context.Context, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	lookCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		node, err := u.status(lookCtx, name)
		if err == nil {
			ok, jerr := u.comp.Bool(orchestration.PlaceJoined, u.d.Join.Joined, map[string]any{"node": node, "role": node["role"]})
			if jerr == nil && ok && time.Now().Before(deadline) {
				return nil
			}
			err = jerr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%s did not join within %s: joined %q does not hold (%v)", name, timeout, u.d.Join.Joined, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(u.Poll, time.Until(deadline))):
		}
	}
}

// status returns the node as the joined and clusterIdOf expressions see it. This is the declared
// node plus the materials from its status and the facts from its flavor's facts hook, if there is
// one.
func (u *run) status(ctx context.Context, name string) (map[string]any, error) {
	node := map[string]any{}
	for k, v := range u.nodes[name] {
		node[k] = v
	}
	facts := map[string]any{}
	err := u.Call(ctx, name, func(conn *client.Conn) error {
		st, err := conn.Status(ctx, &nodev1.StatusRequest{})
		if err != nil {
			return err
		}
		node["materials"] = orchestration.MaterialsOf(st.GetMaterials())
		if fh := u.d.Facts; fh != nil {
			a, err := hookcall.Call(ctx, conn, hookcall.Request{Hook: fh.Hook, Cluster: u.Cluster, Target: name})
			if err == nil && a.Facts != nil {
				facts = a.Facts
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	node["status"] = map[string]any{u.d.Flavor: facts}
	return node, nil
}

// deliver sends the node its materials and reports it.
func (u *run) deliver(ctx context.Context, name string) error {
	if err := u.reach(ctx, name, func() error { return u.DeliverMaterials(ctx, name) }); err != nil {
		return err
	}
	u.say("  materials %s", name)
	return nil
}

// joinTimeout is how long a node may take to join: join.timeout, or DefaultJoinTimeout if unset.
func (u *run) joinTimeout() time.Duration {
	if u.d.Join != nil && u.d.Join.Timeout != 0 {
		return time.Duration(u.d.Join.Timeout)
	}
	return orchestration.DefaultJoinTimeout
}

// reach repeats call every Poll until the node answers, for at most the join timeout. A node that
// was just installed may still be booting. Only a call that got no answer is repeated, for example
// because the connection was refused or reset. An error from the node itself is returned. The wait
// is reported once.
func (u *run) reach(ctx context.Context, name string, call func() error) error {
	deadline := time.Now().Add(u.joinTimeout())
	said := false
	for {
		err := call()
		if err == nil || !unreached(err) || !time.Now().Before(deadline) {
			return err
		}
		if !said {
			u.say("  %s does not answer yet: %v; waiting for it", name, err)
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(u.Poll, time.Until(deadline))):
		}
	}
}

// unreached reports whether a call failed because the node was not up: its connection was refused,
// reset or closed, or connect returned Unavailable. An error sent by the node itself does not
// count.
func unreached(err error) bool {
	if client.FromNode(err) {
		return false
	}
	return connect.CodeOf(err) == connect.CodeUnavailable || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
