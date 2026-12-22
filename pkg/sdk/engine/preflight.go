package engine

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// preflight checks the requirements of the run's descriptors before the run starts:
//
//   - The --set values are flags of their flavor's descriptor.
//   - The consistency rules hold for the cluster's desired documents.
//   - The constraints hold for the state in which the run leaves the cluster.
//   - No disruptive gate that the run passes has its condition met, unless the run allows
//     disruption. The reasons are then printed.
//   - The cluster's health is OK, unless the run allows it to be degraded.
//
// A recovering run skips these checks. Every run first refuses to reboot a node of the container
// platform, before any hook holds it.
func (e *Engine) preflight(ctx context.Context) error {
	if err := e.checkReboots(); err != nil {
		return err
	}
	if e.req.Recover {
		return nil
	}
	ds := e.descriptors()
	if err := e.checkSet(ds); err != nil {
		return err
	}
	for _, fl := range slices.Sorted(maps.Keys(ds)) {
		p := ds[fl]
		cluster, err := p.clusterVars()
		if err != nil {
			return err
		}
		for _, r := range p.d.Consistency {
			if err := p.rule(orchestration.PlaceConsistency, "consistency", r, map[string]any{"cluster": cluster, "flags": p.flags}); err != nil {
				return err
			}
		}
		if len(p.d.Constraints) > 0 {
			after, err := p.afterCluster()
			if err != nil {
				return err
			}
			vars := map[string]any{"cluster": after, "change": p.noChange(), "flags": p.flags}
			for _, r := range p.d.Constraints {
				if err := p.rule(orchestration.PlaceConstraint, "constraint", r, vars); err != nil {
					return err
				}
			}
		}
	}
	if err := e.disruptions(ctx); err != nil {
		return err
	}
	return e.preflightHealth(ctx)
}

// unrebootableError refuses a run that would reboot a node of the container platform. It has the
// same reason as chalkd, which also refuses such a reboot.
type unrebootableError struct{ Node string }

func (e *unrebootableError) Error() string {
	return e.Node + " runs on the container platform, which cannot reboot: restart its container instead"
}

func (e *unrebootableError) ReasonDetail() (reason.Reason, map[string]string) {
	return reason.UnsupportedOnPlatform, nil
}

// checkReboots refuses a run that reboots a node of the container platform.
func (e *Engine) checkReboots() error {
	if e.req.Kind == KindDeliver || e.req.Until != UntilReboot {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
		if e.nodes[name].platform == constants.ContainerPlatform {
			return &unrebootableError{Node: name}
		}
	}
	return nil
}

// checkSet refuses a --set value in these cases:
//
//   - No node of the run has the flavor.
//   - The flavor's images have no descriptor.
//   - The descriptor does not have the flag.
//   - The value does not parse as the flag's type.
func (e *Engine) checkSet(ds map[string]*descriptorPolicy) error {
	carried := map[string]bool{}
	for _, n := range e.nodes {
		carried[n.flavor] = true
	}
	for _, fl := range slices.Sorted(maps.Keys(e.req.Set)) {
		for _, name := range slices.Sorted(maps.Keys(e.req.Set[fl])) {
			set := "--set " + fl + "." + name
			p := ds[fl]
			switch {
			case !carried[fl]:
				return fmt.Errorf("%s: no node of the run carries the %s flavor", set, fl)
			case p == nil:
				return fmt.Errorf("%s: the images of the %s flavor carry no orchestration descriptor, so it has no flags", set, fl)
			}
			f, ok := p.d.Flags[name]
			if !ok {
				return fmt.Errorf("%s: the %s flavor has no flag %s (it has: %s)", set, fl, name, strings.Join(slices.Sorted(maps.Keys(p.d.Flags)), ", "))
			}
			if _, err := parseFlag(f.Type, e.req.Set[fl][name]); err != nil {
				return fmt.Errorf("%s: %q is no %s", set, e.req.Set[fl][name], f.Type)
			}
		}
	}
	return nil
}

// rule evaluates the rule r of place with vars, and returns an error with the rule's message if it
// does not hold.
func (p *descriptorPolicy) rule(place orchestration.Place, what string, r orchestration.Rule, vars map[string]any) error {
	ok, err := p.c.Bool(place, r.Rule, vars)
	if err != nil {
		return fmt.Errorf("%s %s: %w", what, r.Name, err)
	}
	if ok {
		return nil
	}
	msg, err := p.c.Eval(place, r.Message, vars)
	if err != nil {
		return fmt.Errorf("%s %s does not hold, and its message: %w", what, r.Name, err)
	}
	return fmt.Errorf("%s %s: %v", what, r.Name, msg)
}

// afterCluster returns the cluster as the run leaves it. Each node has an after, with the image and
// config it runs once the run has ended and what changes for it. A node of the run has its desired
// image if the run reboots it, and its desired config if the run delivers it, see delivers. All
// other nodes keep what they run, and their changes are computed with their running state as the
// desired one.
func (p *descriptorPolicy) afterCluster() (map[string]any, error) {
	cluster, err := p.clusterCopy()
	if err != nil {
		return nil, err
	}
	reboots := p.e.req.Until == UntilReboot
	for _, v := range cluster["nodes"].([]any) {
		n := v.(map[string]any)
		name := n["name"].(string)
		after := map[string]any{"image": n["image"], "config": n["config"]}
		var change map[string]any
		if p.e.nodes[name] != nil {
			desired := n["desired"].(map[string]any)
			if reboots {
				after["image"] = desired["image"]
			}
			if p.delivers(name) {
				after["config"] = desired["config"]
			}
			change, err = p.change(name)
		} else {
			change, err = p.unchanged(name)
		}
		if err != nil {
			return nil, err
		}
		after["change"] = change
		n["after"] = after
	}
	return cluster, nil
}

// noChange returns the change of a node that the run does not change. It has no image and no
// documents, and the descriptor's changes are unset.
func (p *descriptorPolicy) noChange() map[string]any {
	return map[string]any{"image": false, "documents": []any{}, p.flavor: map[string]any{}}
}

// DisruptionError refuses a run that would pass a disruptive gate whose condition holds, without
// Request.AllowDisruption. Reasons are the gates' reasons. The message does not say how to allow
// the disruption, because this depends on the caller. For chalkctl it is --allow-disruption.
type DisruptionError struct{ Reasons []string }

func (e *DisruptionError) Error() string {
	return cmp.Or(strings.Join(e.Reasons, "\n"), "a disruptive gate's condition holds")
}

// disruptions refuses a run that passes a disruptive gate whose condition holds, and lists the
// reasons. If the run allows disruption, it prints them instead.
//
// A node passes the beforeReboot gates if the run holds and reboots it. It passes the
// beforeDelivery gates if a delivery gives it its config, or if an upgrade does so because the node
// already runs its image. A node that already runs the config passes none.
func (e *Engine) disruptions(ctx context.Context) error {
	var reasons, lines []string
	for _, name := range slices.Sorted(maps.Keys(e.nodes)) {
		n := e.nodes[name]
		p, ok := n.policy.(*descriptorPolicy)
		if !ok {
			continue
		}
		// A node that the resumed run finished passes no gate again.
		if old := e.req.Resume; old != nil {
			if nr := resumedNode(old, name); nr != nil && nr.State == Done {
				continue
			}
		}
		var ph Phase
		switch {
		// A node that already runs the config gets no delivery, unless it is refreshed.
		case e.req.Kind == KindDeliver && n.runs != "" && n.runs == n.version && !n.refresh:
			continue
		case e.req.Kind == KindDeliver:
			ph = BeforeDelivery
		// In an upgrade, a node that already runs the image gets its config live, unless it runs
		// that config too. The front end of an upgrade chooses the config after the plan. If the
		// config is not known yet, the node is therefore checked.
		case e.req.Kind == KindUpgrade && p.delivers(name) && !p.targetsOther(name):
			if d := e.Delivery(name); d != nil && n.status.GetConfigVersion() == d.Version {
				continue
			}
			ph = BeforeDelivery
		case e.req.Kind != KindDeliver && e.req.Until == UntilReboot && !e.req.NoHold:
			ph = BeforeReboot
		default:
			continue
		}
		for _, s := range p.d.Phases[string(ph)].Gates {
			if s.Disruptive == nil {
				continue
			}
			if s.When != "" {
				ok, err := e.applies(ctx, n, ph, p.hook(ph, s, true))
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
			}
			holds, reason, err := p.disruption(s, name)
			if err != nil {
				return err
			}
			if holds {
				reasons = append(reasons, reason)
				lines = append(lines, fmt.Sprintf("%s: %s gate %s: disruptive, allowed: %q", name, ph, s.Hook, reason))
			}
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	if !e.req.AllowDisruption {
		return &DisruptionError{Reasons: reasons}
	}
	for _, line := range lines {
		e.say("%s", line)
	}
	return nil
}
