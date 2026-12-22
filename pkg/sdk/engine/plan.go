package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
)

// Plan reads the nodes that the request selects and plans the run: their roles, the coordinators,
// the waves and, for a rollback, the image the nodes vote for. An upgrade's images are checked
// against the constraints, unless the run recovers its nodes. Plan changes nothing. Start saves the
// record that it returns.
func (e *Engine) Plan(ctx context.Context, req Request) (*Record, error) {
	if err := e.check(req); err != nil {
		return nil, err
	}
	if req.Until == "" {
		req.Until = UntilReboot
		if req.Kind == KindDeliver {
			req.Until = UntilConfirm
		}
	}
	e.req, e.nodes, e.ordered, e.coordinators, e.descriptorWaves = req, map[string]*node{}, map[string]bool{}, nil, nil
	// A resume withholds config if the original run did, even if the credentials now allow the
	// config.
	if req.Resume != nil && req.Resume.Inputs.ConfigWithheld {
		e.Withhold("config not delivered: run %s withheld it; each node gives the image its pending config, else carries its own over", req.Resume.ID)
	}
	e.buildPolicies()
	var err error
	switch req.Kind {
	case KindUpgrade:
		if err = e.planUpgrade(ctx); err == nil {
			err = e.checkImages(ctx)
		}
	case KindRollback:
		err = e.planRollback(ctx)
	case KindReboot, KindDisrupt:
		err = e.planReboot(ctx)
	case KindDeliver:
		err = e.planDeliver(ctx)
	default:
		err = fmt.Errorf("no run of the kind %q", req.Kind)
	}
	if err == nil {
		err = e.planWaves()
	}
	if err == nil {
		err = e.preflight(ctx)
	}
	if err != nil {
		return nil, err
	}
	return e.record(), nil
}

// untils lists the Until values that each kind of run accepts. The zero Until is the kind's
// default.
var untils = map[Kind][]Until{
	KindUpgrade:  {UntilStage, UntilActivate, UntilReboot},
	KindRollback: {UntilActivate, UntilReboot},
	KindReboot:   {UntilReboot},
	KindDisrupt:  {UntilReboot},
	KindDeliver:  {UntilDeliver, UntilConfirm},
}

// check refuses a request that the engine cannot run.
func (e *Engine) check(req Request) error {
	if allowed, ok := untils[req.Kind]; ok && req.Until != "" && !slices.Contains(allowed, req.Until) {
		var names []string
		for _, u := range allowed {
			names = append(names, string(u))
		}
		return fmt.Errorf("a run of the kind %s stops at %s, not at %s", req.Kind, strings.Join(names, " or "), req.Until)
	}
	switch req.Kind {
	case KindUpgrade:
		for _, name := range req.Nodes {
			if req.Images[name] == nil {
				return fmt.Errorf("an upgrade needs an image for %s", name)
			}
		}
		// The record identifies images by name and architecture, so these must be unique.
		named := map[string][]string{}
		for _, node := range slices.Sorted(maps.Keys(req.Images)) {
			img := req.Images[node]
			for _, first := range named[img.Name()] {
				h, g := req.Images[first].Header(), img.Header()
				if bytes.Equal(h.GetRootHash(), g.GetRootHash()) {
					continue
				}
				if h.GetArchitecture() == "" || g.GetArchitecture() == "" || h.GetArchitecture() == g.GetArchitecture() {
					return fmt.Errorf("%s and %s get different images called %s; an upgrade tells its images apart by their names and architectures", first, node, img.Name())
				}
			}
			named[img.Name()] = append(named[img.Name()], node)
		}
	case KindReboot:
		if len(req.Nodes) != 1 {
			return fmt.Errorf("a reboot takes one node, not %d", len(req.Nodes))
		}
	case KindDisrupt:
		switch {
		case len(req.Nodes) != 1:
			return fmt.Errorf("a disruption takes one node, not %d", len(req.Nodes))
		case req.HandOver == nil:
			return errors.New("a disruption needs HandOver")
		case req.NoHold, req.Recover:
			return errors.New("a disruption always holds its node through its flavor: its hold is what makes the interruption safe")
		}
	case KindDeliver:
		if e.FrontEnd == nil || e.Dial == nil {
			return errors.New("a delivery needs the engine's FrontEnd and Dial")
		}
	}
	return nil
}

// record returns the run's record as planned.
func (e *Engine) record() *Record {
	r := e.req
	in := Inputs{
		Command: r.Command, Nodes: r.Named, Image: r.Image, Until: r.Until, MaxUnavailable: r.MaxUnavailable,
		Recover: r.Recover, RetryFailed: r.RetryFailed, NoHold: r.NoHold, NoConfirm: r.NoConfirm,
		Options: r.Options, ConfigWithheld: e.Withheld(), Flags: r.Flags, AllowDisruption: r.AllowDisruption, Set: r.Set,
		AllowDegraded: r.AllowDegraded,
	}
	if r.MaxPause > 0 {
		in.MaxPause = r.MaxPause.String()
	}
	if r.Timeout > 0 {
		in.Timeout = r.Timeout.String()
	}
	if r.Try > 0 {
		in.Try = r.Try.String()
	}
	e.rollbackTo.record(&in)
	labels := imageLabels(r.Images)
	for _, name := range slices.Sorted(maps.Keys(r.Images)) {
		img := r.Images[name]
		if in.Images == nil {
			in.Images = map[string]ImageInput{}
		}
		ii := in.Images[labels[name]]
		ii.Nodes = append(ii.Nodes, name)
		ii.To = hex.EncodeToString(img.Header().GetRootHash())
		ii.Source, ii.Architecture = img.Origin(), img.Header().GetArchitecture()
		in.Images[labels[name]] = ii
	}
	delivery := DeliveryReboot
	if r.Kind == KindDeliver {
		delivery = DeliveryLive
	}
	stage := Stage{Stage: string(r.Kind), Delivery: delivery, State: Running, Waves: e.waves(), Nodes: map[string]*NodeRecord{}}
	for name, n := range e.nodes {
		stage.Nodes[name] = e.newNodeRecord(n)
	}
	return &Record{APIVersion: APIVersion, Cluster: e.Nodes.Cluster().Name(), Kind: r.Kind, Executor: e.Executor, Inputs: in, Policies: e.selected, Plan: []Stage{stage}, Degraded: e.degradedStart}
}

// newNodeRecord returns the record of a node, with its role, that the run has not changed yet.
func (e *Engine) newNodeRecord(n *node) *NodeRecord {
	o, _ := e.seenAs(n.name)
	// A recovering run keeps no observations, but a rollback knows the architectures.
	nr := &NodeRecord{State: Pending, Architecture: cmp.Or(e.rollbackTo.architectures[n.name], e.architectureOf(n.name, o.Info))}
	switch {
	case e.goesFirst(n) || n.coordinator():
		nr.Role = "coordinator"
	case n.member():
		nr.Role = "member"
	}
	return nr
}

// observed returns what the front end read of the node called name. If it read nothing, Observe
// reads the node now.
func (e *Engine) observed(ctx context.Context, name string) (Observation, error) {
	if o, ok := e.req.Observed[name]; ok {
		if !e.req.Recover {
			e.see(name, o)
		}
		return o, nil
	}
	return e.Observe(ctx, name, !e.req.Recover)
}

// newNode returns the run's node for the observation. Its role comes from its flavor's descriptor,
// or from the flavor's Go roles if there is no descriptor.
func (e *Engine) newNode(name string, o Observation) (*node, error) {
	n := &node{name: name, flavor: o.Info.GetFlavor(), platform: o.Info.GetPlatform(), status: o.Status}
	if p, ok := e.policies[n.flavor].(*descriptorPolicy); ok {
		role, err := p.role(name)
		if err != nil {
			return nil, err
		}
		n.policy, n.role = p, role
		return n, nil
	}
	if o.Roled {
		n.policy, n.role = e.policies[n.flavor], o.Role
	}
	return n, nil
}

// planUpgrade plans the upgrade of each chosen node to its image.
func (e *Engine) planUpgrade(ctx context.Context) error {
	obs := map[string]Observation{}
	for _, name := range e.req.Nodes {
		o, err := e.observed(ctx, name)
		if err != nil {
			return err
		}
		if err := e.req.Resume.CheckTrial(name, o.Status); err != nil {
			return err
		}
		obs[name] = o
		img := e.req.Images[name]
		if has, needs := o.Info.GetArchitecture(), img.Header().GetArchitecture(); has != "" && needs != "" && has != needs {
			return fmt.Errorf("%s is an %s node, but gets the image %s for %s; set the node's architecture in the cluster files, or give it an image for %s", name, has, img.Name(), needs, has)
		}
	}
	if err := e.follow(ctx, obs); err != nil {
		return err
	}
	probed := map[string]bool{}
	for _, name := range e.req.Nodes {
		n, err := e.newNode(name, obs[name])
		if err != nil {
			return err
		}
		n.image = e.req.Images[name]
		e.nodes[name] = n
		probed[name] = n.coordinator()
	}
	return e.coordinate(ctx, probed)
}

// coordinate finds the cluster's coordinators with findCoordinators. A run that reboots its nodes
// holds each of them. It therefore stops if a node needs a coordinator and the cluster has none.
func (e *Engine) coordinate(ctx context.Context, probed map[string]bool) error {
	if e.req.Recover {
		return nil
	}
	var held []*node
	if e.req.Until == UntilReboot {
		for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
			held = append(held, e.nodes[name])
		}
	}
	return e.findCoordinators(ctx, probed, held)
}

// findCoordinators collects the nodes that act for the others. These are nodes that report the
// coordinator role and nodes that the cluster's documents declare as coordinators. It therefore
// needs every node's role, even of nodes that the run does not change. The role comes from the
// front end's observation or, on a partial cluster, from a probe. If there is no coordinator and a
// held member needs one, the run stops.
func (e *Engine) findCoordinators(ctx context.Context, probed map[string]bool, held []*node) error {
	c := e.Nodes.Cluster()
	ds := e.descriptors()
	for _, name := range e.req.All {
		if _, ok := probed[name]; !ok {
			if o, seen := e.seenAs(name); seen {
				if p := ds[o.Info.GetFlavor()]; p != nil {
					role, err := p.role(name)
					if err != nil {
						return err
					}
					probed[name] = role.Coordinator
				}
			}
		}
		if _, ok := probed[name]; !ok {
			o := e.req.Observed[name]
			if !o.Roled && c.Partial() {
				var err error
				if o, err = e.Observe(ctx, name, true); err != nil {
					return err
				}
			}
			if o.Roled {
				probed[name] = o.Role.Coordinator
			}
		}
		declared := false
		for _, r := range flavor.Hooks[flavor.Roles](e.Flavors) {
			role, err := r.DeclaredRole(c, name)
			if err != nil {
				return err
			}
			declared = declared || role.Coordinator
		}
		// A descriptor declares the roles of its own flavor's nodes only, and a node that was not
		// read may have any flavor.
		o, seen := e.seenAs(name)
		for fl, p := range ds {
			if !seen || o.Info.GetFlavor() == fl {
				declared = declared || p.declaredCoordinator(name)
			}
		}
		if probed[name] || declared {
			e.coordinators = append(e.coordinators, name)
		}
	}
	if len(e.coordinators) == 0 {
		for _, n := range held {
			if n.member() {
				if err := n.policy.NoCoordinator(n.name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// candidates returns the nodes that the request selects, or every node if it selects none.
func (e *Engine) candidates() ([]string, error) {
	candidates := e.req.Nodes
	if len(candidates) == 0 {
		candidates = e.req.All
	}
	if len(candidates) == 0 && e.Nodes.Cluster().Partial() {
		return nil, errors.New("without cluster files, give each node's address with --address NODE=ADDR")
	}
	return candidates, nil
}

// planRollback chooses the image that a rollback boots, before anything is sent to a node. It is
// the one image that the nodes of an architecture vote for, see rollbackVote. A node without a vote must already run
// that image. Running the command again after a stopped run picks the same image, so it continues
// the rollback and does not move nodes forward again.
func (e *Engine) planRollback(ctx context.Context) error {
	candidates, err := e.candidates()
	if err != nil {
		return err
	}
	obs := map[string]Observation{}
	boots := map[string]*nodev1.BootStatus{}
	for _, name := range candidates {
		o, err := e.observed(ctx, name)
		if err != nil {
			return err
		}
		b := o.Status.GetBoot()
		if b.GetError() != "" {
			return fmt.Errorf("%s: its boot is unknown: %s", name, b.GetError())
		}
		if err := TrialOpen(name, o.Status); err != nil {
			return err
		}
		obs[name], boots[name] = o, b
	}
	e.rollbackTo = rollback{architectures: e.architectures(obs), images: map[string]*nodev1.BootImage{}}
	byArchitecture := map[string][]string{}
	for _, name := range candidates {
		a := e.rollbackTo.architectures[name]
		byArchitecture[a] = append(byArchitecture[a], name)
	}
	for _, a := range slices.Sorted(maps.Keys(byArchitecture)) {
		votes := map[string][]string{}
		images := map[string]*nodev1.BootImage{}
		for _, name := range byArchitecture[a] {
			v := rollbackVote(boots[name])
			if v == nil {
				continue
			}
			key := hex.EncodeToString(v.GetRootHash())
			votes[key] = append(votes[key], name)
			// Prefer a status that has the image's provenance, because it gives the best name.
			if images[key] == nil || images[key].GetRevision() == "" && images[key].GetTag() == "" {
				images[key] = v
			}
		}
		target, err := rollbackTarget(votes, images)
		if err != nil {
			return err
		}
		e.rollbackTo.images[a] = target
	}
	if err := e.rollbackTo.oneRelease(); err != nil {
		return err
	}
	for _, name := range candidates {
		target := e.rollbackTo.of(name)
		if b := boots[name]; rollbackVote(b) == nil && !bytes.Equal(b.GetRunning().GetRootHash(), target.GetRootHash()) {
			return fmt.Errorf("%s does not run %s, which the other nodes roll back to, and keeps no previous image: %s; leave it out by naming the other nodes", name, statusview.BootImageName(target), noPrevious(b))
		}
	}
	if err := e.follow(ctx, obs); err != nil {
		return err
	}
	probed := map[string]bool{}
	for _, name := range candidates {
		n, err := e.newNode(name, obs[name])
		if err != nil {
			return err
		}
		e.nodes[name], probed[name] = n, n.coordinator()
	}
	return e.coordinate(ctx, probed)
}

// rollbackVote returns the image that a rollback would boot on a node, according to its status. If
// a rollback already changed the node, this is the image it runs or boots next. Otherwise it is the
// previous image. It returns nil if there is neither.
func rollbackVote(b *nodev1.BootStatus) *nodev1.BootImage {
	if b.GetRollback() != nil {
		return b.GetRollback()
	}
	return b.GetPrevious()
}

// rollbackTarget returns the one image that has votes. It fails if there is none or more than one.
func rollbackTarget(votes map[string][]string, images map[string]*nodev1.BootImage) (*nodev1.BootImage, error) {
	switch len(votes) {
	case 0:
		return nil, errors.New("no node keeps a previous image to roll back to: an upgrade found healthy keeps the image before it, until the next upgrade")
	case 1:
		for key := range images {
			return images[key], nil
		}
	}
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(votes)) {
		parts = append(parts, strings.Join(votes[key], ", ")+" to "+statusview.BootImageName(images[key]))
	}
	return nil, fmt.Errorf("the nodes roll back to different images: %s; roll them back separately by naming their nodes", strings.Join(parts, "; "))
}

// noPrevious explains why a node's status has no previous image.
func noPrevious(b *nodev1.BootStatus) string {
	switch {
	case b.GetStagedState() == nodev1.SlotState_SLOT_STATE_STAGED:
		return "its inactive slot holds " + statusview.BootImageName(b.GetStaged()) + ", staged; chalkctl node activate makes it boot next"
	case b.GetStaged() != nil:
		return "its inactive slot holds " + statusview.BootImageName(b.GetStaged()) + ", which boots next; chalkctl node reboot boots it"
	}
	return "its inactive slot holds no image it booted before, as after an install, or an upgrade or rollback it fell back from"
}

// TrialHold reports what blocks changes to a node with the status st, by the same rules as the
// node. unreadable means that the trial record cannot be read, which blocks every change but a
// rollback. Otherwise tr is the open trial, if any.
//
// A trial does not block changes if the node already runs the config from before it again, after a
// rollback at the deadline failed. The node finishes that rollback first.
func TrialHold(st *nodev1.StatusResponse) (tr *nodev1.ConfigTrial, unreadable bool) {
	if st.GetTrialError() != "" {
		return nil, true
	}
	if tr = st.GetTrial(); tr == nil || st.GetConfigVersion() == tr.PreviousVersion {
		return nil, false
	}
	return tr, false
}

// TrialOpen returns an error if TrialHold finds that changes to the node are blocked. The node
// would refuse them too.
func TrialOpen(name string, st *nodev1.StatusResponse) error {
	tr, unreadable := TrialHold(st)
	if unreadable {
		return &flavor.NodeError{Node: name, Err: fmt.Errorf("%s: the record of a config's trial cannot be read: %s; other changes are refused until chalkctl config rollback %s restores the previous config", name, st.GetTrialError(), name), Named: true}
	}
	if tr == nil {
		return nil
	}
	return &flavor.NodeError{Node: name, Err: fmt.Errorf("%s runs config %s on trial until %s; confirm it with chalkctl config confirm %s, or roll it back with chalkctl config rollback %s, first",
		name, tr.Version, statusview.DeadlineOf(tr), name, name), Named: true}
}

// planReboot plans the reboot of one node into the image that it boots next. This is the image that
// an upgrade or a rollback activated, or else the one it runs.
func (e *Engine) planReboot(ctx context.Context) error {
	name := e.req.Nodes[0]
	o, err := e.observed(ctx, name)
	if err != nil {
		return err
	}
	if boot := o.Status.GetBoot(); boot.GetError() != "" {
		return fmt.Errorf("%s: its boot is unknown: %s", name, boot.GetError())
	}
	if err := e.follow(ctx, map[string]Observation{name: o}); err != nil {
		return err
	}
	n, err := e.newNode(name, o)
	if err != nil {
		return err
	}
	e.nodes[name] = n
	if e.req.NoHold {
		return nil
	}
	return e.findCoordinators(ctx, map[string]bool{name: n.coordinator()}, []*node{n})
}

// planDeliver reads each node's flavor before anything is delivered. For several nodes, a resume or
// a front end that refreshes, it also reads the node's status and the version it gets. If a
// constraint reports a change, it also reads the nodes' roles, checks the constraints against the
// versions that the cluster's nodes run, and finds the coordinators.
func (e *Engine) planDeliver(ctx context.Context) error {
	names := e.req.Nodes
	obs := map[string]Observation{}
	for _, name := range names {
		n := &node{name: name}
		if err := e.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			info, err := conn.Info(ctx, &nodev1.InfoRequest{})
			if err != nil {
				return err
			}
			n.flavor = info.GetFlavor()
			o := Observation{Info: info}
			// A recovery does not follow a descriptor and uses only the core API.
			if n.flavor != "" && !e.req.Recover {
				if o.Bundle, _, err = e.contractOf(ctx, conn, false); err != nil {
					return err
				}
			}
			obs[name] = o
			// Several nodes are all checked before the first one gets anything. A single node is
			// checked by its delivery, unless a resume or a refresh reads what it runs.
			_, refresher := e.FrontEnd.(Refresher)
			if len(names) > 1 || e.req.Resume != nil || refresher {
				st, err := conn.Status(ctx, &nodev1.StatusRequest{})
				if err != nil {
					return err
				}
				if err := e.req.Resume.CheckTrial(name, st); err != nil {
					return err
				}
				if n.version, err = e.FrontEnd.Version(ctx, conn, name); err != nil {
					return err
				}
				n.runs, n.status = st.ConfigVersion, st
				if r, ok := e.FrontEnd.(Refresher); ok && n.runs == n.version {
					if n.refresh, err = r.Refresh(ctx, conn, name); err != nil {
						return err
					}
				}
				// A single node without a refresh is still checked by its delivery, which it gets
				// even if it already runs the config.
				if len(names) == 1 && e.req.Resume == nil && !n.refresh {
					n.version, n.runs, n.status = "", "", nil
				}
			}
			// For a flavor with a descriptor, only the descriptor's order decides the order of a
			// delivery.
			if o.Bundle != nil && o.Bundle.Descriptor != nil {
				return nil
			}
			return e.changes(ctx, conn, n)
		}); err != nil {
			return err
		}
		e.nodes[name] = n
	}
	if err := e.follow(ctx, obs); err != nil {
		return err
	}
	for _, name := range names {
		n := e.nodes[name]
		if p, ok := e.policies[n.flavor].(*descriptorPolicy); ok {
			role, err := p.role(name)
			if err != nil {
				return err
			}
			n.policy, n.role = p, role
		}
	}
	if err := e.planWaves(); err != nil {
		return err
	}
	if !e.Ordered() {
		return nil
	}
	if e.req.RefuseOrdered != nil {
		return e.req.RefuseOrdered
	}
	// The next node gets the config only once a coordinator's trial is confirmed. Otherwise a
	// coordinator whose trial is rolled back could run an older config than the others.
	if e.req.NoConfirm && e.req.Until != UntilDeliver && len(names) > 1 {
		return errors.New("an ordered delivery confirms each coordinator's trial before the next node gets the config, so it cannot leave the trials of several nodes open; deliver to one node at a time to leave its trial open")
	}
	probed := map[string]bool{}
	for _, name := range names {
		n := e.nodes[name]
		if n.policy != nil {
			probed[name] = n.coordinator()
			continue
		}
		if err := e.Nodes.Call(ctx, name, func(conn *client.Conn) error {
			role, roled, err := e.readRole(ctx, conn, n.flavor)
			if roled {
				n.policy, n.role = e.policies[n.flavor], role
			}
			return err
		}); err != nil {
			return err
		}
		probed[name] = n.coordinator()
	}
	for _, fl := range slices.Sorted(maps.Keys(e.ordered)) {
		p := e.policies[fl]
		for _, c := range p.Constraints() {
			if err := c.CheckConfig(ctx, e.constraintExec(p), names); err != nil {
				return err
			}
		}
	}
	return e.findCoordinators(ctx, probed, nil)
}

// changes asks the constraints of the node's flavor whether the delivery changes something they
// check, compared with the config the node runs. It reads that config on conn and prints the
// changes. If there are any, the flavor decides the order of the delivery.
func (e *Engine) changes(ctx context.Context, conn *client.Conn, n *node) error {
	p := e.policies[n.flavor]
	if p == nil || len(p.Constraints()) == 0 {
		return nil
	}
	running, err := sdk.SlotConfig(ctx, conn, false)
	if err != nil {
		return err
	}
	for _, c := range p.Constraints() {
		change, err := c.Changes(e.constraintExec(p), n.name, running)
		if err != nil {
			return err
		}
		if change != "" {
			e.say("%s: the config changes %s", n.name, change)
			e.ordered[n.flavor] = true
		}
	}
	return nil
}

// checkImages lets the constraints refuse images that would violate them, given what the cluster's
// nodes run. This happens before any node gets its image.
func (e *Engine) checkImages(ctx context.Context) error {
	if e.req.Recover {
		return nil
	}
	facts := map[string][]byte{}
	for name, n := range e.nodes {
		if n.image != nil && n.image.Facts() != nil {
			facts[name] = n.image.Facts()
		}
	}
	for _, fl := range slices.Sorted(maps.Keys(e.policies)) {
		p := e.policies[fl]
		for _, c := range p.Constraints() {
			if err := c.CheckImages(ctx, e.constraintExec(p), facts); err != nil {
				return err
			}
		}
	}
	return nil
}

// ConfigChanges describes what the cluster's config would change on node, compared with running,
// among the things that a flavor's constraint checks. It returns "" if there is nothing. An upgrade
// refuses such config.
func (e *Engine) ConfigChanges(node string, running config.Redacted) (string, error) {
	for _, fl := range slices.Sorted(maps.Keys(e.policies)) {
		p := e.policies[fl]
		for _, c := range p.Constraints() {
			change, err := c.Changes(e.constraintExec(p), node, running)
			if err != nil || change != "" {
				return change, err
			}
		}
	}
	return "", nil
}

// Constrained reports whether a flavor's policy in the run has constraints on the delivered config.
func (e *Engine) Constrained() bool {
	for _, p := range e.policies {
		if len(p.Constraints()) > 0 {
			return true
		}
	}
	return false
}

// deliverySummary prints, after a delivery stopped, which nodes run which versions of what the
// ordered flavors' constraints check.
func (e *Engine) deliverySummary(ctx context.Context) {
	for _, fl := range slices.Sorted(maps.Keys(e.ordered)) {
		p := e.policies[fl]
		for _, c := range p.Constraints() {
			for _, line := range c.Summary(ctx, e.constraintExec(p)) {
				e.say("%s", line)
			}
		}
	}
}
