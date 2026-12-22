package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// contractOf reads the orchestration bundle and the flavor facts of an image on the node behind
// conn. This is the running image or, with staged, the one in the inactive slot.
func (e *Engine) contractOf(ctx context.Context, conn *client.Conn, staged bool) (*orchestration.Bundle, map[string]any, error) {
	which := "runs"
	if staged {
		which = "keeps in its inactive slot"
	}
	resp, err := conn.Contract(ctx, &nodev1.ContractRequest{Staged: staged})
	if err != nil {
		return nil, nil, fmt.Errorf("ask for the contract of the image it %s: %w", which, err)
	}
	b, err := orchestration.Load(resp.Orchestration, resp.Hooks)
	if err != nil {
		return nil, nil, fmt.Errorf("the orchestration of the image it %s: %w", which, err)
	}
	return b, imageFacts(resp.FlavorFacts), nil
}

// imageFacts decodes an image's flavor-facts.json into the form that descriptors see as node.image.
// Numbers stay exact. It returns nil without facts, or if they are not a JSON object.
func imageFacts(data []byte) map[string]any {
	if data == nil {
		return nil
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return nil
	}
	return m
}

// compiled returns the bundle with its expressions compiled. Each digest is compiled once.
func (e *Engine) compiled(b *orchestration.Bundle) (*orchestration.Compiled, error) {
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	if c, ok := e.bundles[b.Digest]; ok {
		return c, nil
	}
	c, err := orchestration.Compile(b)
	if err != nil {
		return nil, fmt.Errorf("the orchestration descriptor of flavor %s: %w", b.Descriptor.Flavor, err)
	}
	if e.bundles == nil {
		e.bundles = map[string]*orchestration.Compiled{}
	}
	e.bundles[b.Digest] = c
	return c, nil
}

// factsOf calls the facts hook of the bundle's descriptor on the node called name and returns the
// facts. It returns nil if the descriptor has no facts hook.
func (e *Engine) factsOf(ctx context.Context, conn *client.Conn, name string, b *orchestration.Bundle) (map[string]any, error) {
	d := b.Descriptor
	if d == nil || d.Facts == nil {
		return nil, nil
	}
	resp, err := hookv1connect.NewHookServiceClient(conn.RPC()).Run(ctx, &hookv1.RunRequest{
		Hook: d.Facts.Hook, Cluster: e.Nodes.Cluster().Name(), Run: e.runID(), Step: "facts/" + name, Target: name, Attempt: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("its facts hook %s: %w", d.Facts.Hook, err)
	}
	if resp.Result != hookv1.RunResponse_RESULT_OK {
		return nil, fmt.Errorf("its facts hook %s answered %s: %s", d.Facts.Hook, answerWord(resp), resp.Message)
	}
	return resp.Facts.AsMap(), nil
}

// runID returns the run's ID, or "" before Start.
func (e *Engine) runID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec == nil {
		return ""
	}
	return e.rec.ID
}

// follow decides which orchestration bundle the run follows for each flavor of its nodes. If the
// bundle has a descriptor, the flavor gets a descriptorPolicy in place of its Go policy.
//
//   - An upgrade follows the bundle of its target images. They must agree for each flavor.
//   - A rollback follows the bundle of the image it boots.
//   - A reboot or a delivery follows the bundle the flavor's nodes run. The whole cluster must
//     agree on it.
//   - Nodes of different architectures agree if their bundles are one policy, see onePolicy.
//   - A recovering run follows none.
//
// obs holds what was observed of the run's nodes.
func (e *Engine) follow(ctx context.Context, obs map[string]Observation) error {
	e.selected = make(map[string]PolicySelection)
	if e.req.Recover {
		for _, o := range obs {
			e.selected[o.Info.GetFlavor()] = PolicySelection{Source: "recovery"}
		}
		return nil
	}
	// byFlavor maps each flavor to the carriers of its bundles, by digest.
	byFlavor := map[string]map[string]*carrier{}
	add := func(fl, node, name, architecture string, b *orchestration.Bundle) {
		if fl == "" {
			return
		}
		// A bundle with only a hook table and no descriptor orchestrates nothing.
		digest := ""
		if b != nil && b.Descriptor != nil {
			digest = b.Digest
		} else {
			b = nil
		}
		if byFlavor[fl] == nil {
			byFlavor[fl] = map[string]*carrier{}
		}
		c := byFlavor[fl][digest]
		if c == nil {
			c = &carrier{bundle: b, name: name, architectures: map[string]bool{}}
			byFlavor[fl][digest] = c
		}
		c.nodes = append(c.nodes, node)
		c.architectures[architecture] = true
	}
	source := "running"
	running := false
	var rollback map[string]*orchestration.Bundle
	for _, name := range slices.Sorted(maps.Keys(obs)) {
		o := obs[name]
		fl := o.Info.GetFlavor()
		switch e.req.Kind {
		case KindUpgrade:
			source = "target"
			b, err := e.req.Images[name].Bundle()
			if err != nil {
				return fmt.Errorf("%s: %w", e.req.Images[name].Name(), err)
			}
			add(fl, name, e.req.Images[name].Name(), e.req.Images[name].Header().GetArchitecture(), b)
		case KindRollback:
			if rollback == nil {
				var err error
				if rollback, source, err = e.rollbackBundles(ctx, obs); err != nil {
					return err
				}
			}
			add(fl, name, "", e.rollbackTo.architectures[name], rollback[name])
		default:
			running = running || o.Bundle != nil && o.Bundle.Descriptor != nil
		}
		e.selected[fl] = PolicySelection{Source: source}
	}
	if running {
		// A reboot or a delivery follows what all nodes of the flavor run, so the whole cluster
		// must be read.
		if err := e.observeAll(ctx); err != nil {
			return err
		}
		flavors := map[string]bool{}
		for _, o := range obs {
			flavors[o.Info.GetFlavor()] = true
		}
		for _, name := range slices.Sorted(maps.Keys(e.seen)) {
			if o := e.seen[name]; o.Info != nil && flavors[o.Info.GetFlavor()] {
				add(o.Info.GetFlavor(), name, "", e.architectureOf(name, o.Info), o.Bundle)
			}
		}
	}
	for _, fl := range slices.Sorted(maps.Keys(byFlavor)) {
		digests := byFlavor[fl]
		if !onePolicy(digests) {
			var parts []string
			// Sort by the first node of each. The nodes are already in name order.
			order := slices.SortedFunc(maps.Keys(digests), func(a, b string) int {
				return strings.Compare(digests[a].nodes[0], digests[b].nodes[0])
			})
			for _, digest := range order {
				c := digests[digest]
				part := shortDigest(digest) + " (" + strings.Join(c.nodes, ", ") + ")"
				if c.name != "" {
					part = c.name + " " + part
				}
				parts = append(parts, part)
			}
			if e.req.Kind == KindUpgrade {
				return fmt.Errorf("the images of the %s flavor carry different orchestration descriptors: %s; build them from the same flavor version", fl, strings.Join(parts, ", "))
			}
			return fmt.Errorf("the nodes of the %s flavor run different orchestration descriptors: %s; finish the upgrade first: chalkctl upgrade", fl, strings.Join(parts, ", "))
		}
		selection, b := selectionOf(e.selected[fl].Source, digests)
		if b == nil {
			continue
		}
		c, err := e.compiled(b)
		if err != nil {
			return err
		}
		e.selected[fl] = selection
		p := newDescriptorPolicy(e, fl, c)
		p.digests = slices.Collect(maps.Keys(digests))
		e.policies[fl] = p
	}
	if len(e.descriptors()) == 0 {
		return nil
	}
	return e.observeAll(ctx)
}

// shortDigest cuts a bundle's digest to its first 12 hex digits. It returns "none" for an empty
// digest.
func shortDigest(digest string) string {
	if digest == "" {
		return "none"
	}
	hex := strings.TrimPrefix(digest, "sha256:")
	return "sha256:" + hex[:min(len(hex), 12)] + "…"
}

// rollbackBundles returns, for each node of obs, the bundle of the image that the rollback boots. The
// source is running if the bundles of an architecture could not be read. See rollbackBundlesOf.
func (e *Engine) rollbackBundles(ctx context.Context, obs map[string]Observation) (map[string]*orchestration.Bundle, string, error) {
	out, source := map[string]*orchestration.Bundle{}, "rollback"
	for a, img := range e.rollbackTo.images {
		group := map[string]Observation{}
		for name, o := range obs {
			if e.rollbackTo.architectures[name] == a {
				group[name] = o
			}
		}
		bundles, from, err := e.rollbackBundlesOf(ctx, img.GetRootHash(), group)
		if err != nil {
			return nil, "", err
		}
		maps.Copy(out, bundles)
		if from == "running" {
			source = from
		}
	}
	return out, source, nil
}

// rollbackBundlesOf returns the bundles for the nodes of obs, which all boot the image target. If a
// node of the cluster already runs that image, its bundle is used for all. Otherwise each
// node's inactive slot is asked for its staged contract. chalkd serves none if the slot only keeps
// the previous image. Such a node uses the staged bundle of another node or, if there is none, the
// bundle it runs, as for a reboot.
func (e *Engine) rollbackBundlesOf(ctx context.Context, target []byte, obs map[string]Observation) (map[string]*orchestration.Bundle, string, error) {
	all := func(b *orchestration.Bundle) map[string]*orchestration.Bundle {
		out := map[string]*orchestration.Bundle{}
		for name := range obs {
			out[name] = b
		}
		return out
	}
	runner := func() (*orchestration.Bundle, bool) {
		e.seenMu.Lock()
		defer e.seenMu.Unlock()
		for _, name := range slices.Sorted(maps.Keys(e.seen)) {
			if o := e.seen[name]; bytes.Equal(o.Status.GetBoot().GetRunning().GetRootHash(), target) {
				return o.Bundle, true
			}
		}
		return nil, false
	}
	if b, ok := runner(); ok {
		return all(b), "rollback", nil
	}
	// Read the rest of the cluster only if a node runs a descriptor, because only then can the run
	// follow one.
	if slices.ContainsFunc(slices.Collect(maps.Values(obs)), func(o Observation) bool { return o.Bundle != nil && o.Bundle.Descriptor != nil }) {
		if err := e.observeAll(ctx); err != nil {
			return nil, "", err
		}
		if b, ok := runner(); ok {
			return all(b), "rollback", nil
		}
	}
	staged := map[string]*orchestration.Bundle{}
	var first *orchestration.Bundle
	found := false
	for _, name := range slices.Sorted(maps.Keys(obs)) {
		var b *orchestration.Bundle
		err := e.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			var err error
			b, _, err = e.contractOf(ctx, conn, true)
			return err
		})
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			continue
		case err != nil:
			return nil, "", err
		}
		staged[name] = b
		if !found {
			first, found = b, true
		}
	}
	out := map[string]*orchestration.Bundle{}
	for name, o := range obs {
		switch b, ok := staged[name]; {
		case ok:
			out[name] = b
		case found:
			out[name] = first
		default:
			out[name] = o.Bundle
		}
	}
	if !found {
		return out, "running", nil
	}
	return out, "rollback", nil
}

// descriptors returns the run's descriptor policies by flavor.
func (e *Engine) descriptors() map[string]*descriptorPolicy {
	out := map[string]*descriptorPolicy{}
	for fl, p := range e.policies {
		if d, ok := p.(*descriptorPolicy); ok {
			out[fl] = d
		}
	}
	return out
}

// observeAll observes the nodes of the cluster that the run has not observed yet, including their
// roles. A descriptor's cluster variable needs them. A node is read again if its inputs were not
// read for the descriptor the run follows, for example because its image has no descriptor yet. If
// a node of the run cannot be observed, the plan fails. Any other such node is left out of the
// cluster variable.
func (e *Engine) observeAll(ctx context.Context) error {
	for _, name := range e.clusterNames() {
		run := slices.Contains(e.req.Nodes, name)
		o, ok := e.seenAs(name)
		if !ok {
			var err error
			if o, err = e.observed(ctx, name); err != nil {
				if run {
					return err
				}
				continue
			}
		}
		// The front end may also have read the node for another descriptor's inputs.
		if !readFor(e.inputsOf(o.Info.GetFlavor(), o.Bundle), o) {
			continue
		}
		if _, err := e.Observe(ctx, name, true); err != nil {
			if run {
				return err
			}
			// Leave the node out, so that the descriptor does not see inputs read for another one.
			e.unsee(name)
		}
	}
	return nil
}

// clusterNames returns the names of the cluster's nodes and the run's nodes, sorted and without
// duplicates.
func (e *Engine) clusterNames() []string {
	names := slices.Concat(e.req.All, e.req.Nodes)
	slices.Sort(names)
	return slices.Compact(names)
}

// readFor reports whether the node must be read again because o was not read for the descriptor of
// b. It is false if b is nil.
func readFor(b *orchestration.Bundle, o Observation) bool {
	return b != nil && o.inputs != b.Digest
}

// inputsOf returns the bundle whose descriptor decides which config and facts are read of a node of
// the flavor fl. This is the bundle the run follows for the flavor, or else running, the one the
// node runs. It returns nil if neither has a descriptor.
func (e *Engine) inputsOf(fl string, running *orchestration.Bundle) *orchestration.Bundle {
	if d, ok := e.policies[fl].(*descriptorPolicy); ok {
		return d.c.Bundle
	}
	if running != nil && running.Descriptor != nil {
		return running
	}
	return nil
}

// refresh observes all nodes of the cluster again, because each wave needs fresh facts. It also
// tries nodes that could not be read before. If a node cannot be read now, its earlier observation
// is kept.
func (e *Engine) refresh(ctx context.Context) {
	if len(e.descriptors()) == 0 {
		return
	}
	for _, name := range e.clusterNames() {
		e.Observe(ctx, name, true)
	}
}

// see stores what was read of the node. The descriptors' variables are built from it.
func (e *Engine) see(name string, o Observation) {
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	if e.seen == nil {
		e.seen = map[string]Observation{}
	}
	e.seen[name] = o
	for _, p := range e.policies {
		if d, ok := p.(*descriptorPolicy); ok {
			d.forget()
		}
	}
}

// unread returns the names of the cluster's nodes that the run could not read.
func (e *Engine) unread() []string {
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	var names []string
	for _, name := range e.clusterNames() {
		if _, ok := e.seen[name]; !ok {
			names = append(names, name)
		}
	}
	return names
}

// readUnread tries once more to read the nodes of the cluster that the run could not read.
func (e *Engine) readUnread(ctx context.Context) {
	for _, name := range e.unread() {
		e.Observe(ctx, name, true)
	}
}

// unsee forgets what was read of the node, so the descriptors' cluster variable leaves it out.
func (e *Engine) unsee(name string) {
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	delete(e.seen, name)
	for _, p := range e.policies {
		if d, ok := p.(*descriptorPolicy); ok {
			d.forget()
		}
	}
}

// seenAs returns what was read of the node, and false if it was not read.
func (e *Engine) seenAs(name string) (Observation, bool) {
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	o, ok := e.seen[name]
	return o, ok
}

// answerWord returns a hook's result without the enum prefix. A retry includes its delay and a
// denial its reason.
func answerWord(resp *hookv1.RunResponse) string {
	word := strings.TrimPrefix(resp.Result.String(), "RESULT_")
	switch resp.Result {
	case hookv1.RunResponse_RESULT_RETRY:
		word += " " + resp.RetryAfter.AsDuration().String()
	case hookv1.RunResponse_RESULT_DENIED:
		word += " " + reasonOf(resp)
	}
	return word
}
