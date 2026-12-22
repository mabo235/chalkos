package check

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// Effects are an image's effects by name, and the compiled rules of those that have one.
type Effects struct {
	Defs  map[string]effects.Definition
	Rules []*rules.EffectRule
}

// Delivery is the new state of a node, which the effects compare with older ones: its documents
// with their defaults, the schemas that say which fields are secretRefs, and the states of the
// rendered outputs by name.
type Delivery struct {
	Node      string
	Documents config.Redacted
	Schemas   *schema.Schemas
	Outputs   map[string]outputs.State
}

// Comparison is an older state that the effects compare a delivery with. It has the documents that
// the node ran, the states of the outputs and the hashes of the kinds. Facts are the facts once the
// delivery is applied, OldFacts those before.
type Comparison struct {
	Documents       config.Redacted
	Facts, OldFacts rules.Facts
	Outputs         map[string]outputs.State
	Kinds           map[string]string
}

// Outcome is what a delivery changes: the outputs whose state differs from that in a comparison,
// and the effects that are due. Both are sorted by name.
type Outcome struct {
	Outputs []string
	Effects []Fired
}

// Fired is an effect that a delivery triggers. By lists the causes as "output <name>", "kind
// <name>" or "rule": first outputs and then kinds, each in the order of the effect's definition,
// then the rule.
type Fired struct {
	Name string
	By   []string
}

// Due compares d with each of olds and returns the outputs that change and the effects that are
// due. An effect is due if one of these is true for at least one of olds:
//
//   - the state of one of its outputs differs;
//   - the documents of one of its kinds, or a Secret they reference, differ;
//   - its rule is true.
//
// If a rule cannot be evaluated, it counts as true. A warning then says why, without the values it
// read.
func Due(fx Effects, d Delivery, olds []Comparison) (o Outcome, warnings []string, err error) {
	kinds, err := config.KindHashes(d.Documents, d.Schemas)
	if err != nil {
		return Outcome{}, nil, fmt.Errorf("the kinds of the delivery: %w", err)
	}
	changed := func(name string) bool {
		st, ok := d.Outputs[name]
		return ok && slices.ContainsFunc(olds, func(old Comparison) bool { return st != old.Outputs[name] })
	}
	for _, name := range slices.Sorted(maps.Keys(d.Outputs)) {
		if changed(name) {
			o.Outputs = append(o.Outputs, name)
		}
	}
	ruled := map[string]bool{}
	for _, old := range olds {
		due, errs := rules.Due(fx.Rules, rules.EffectInput{
			Documents: d.Documents, Old: old.Documents, Node: d.Node, Facts: old.Facts, OldFacts: old.OldFacts,
		})
		for _, err := range errs {
			if w := fmt.Sprintf("the rule of %v; taking the effect all the same", err); !slices.Contains(warnings, w) {
				warnings = append(warnings, w)
			}
		}
		for _, r := range due {
			ruled[r.Name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(fx.Defs)) {
		def := fx.Defs[name]
		var by []string
		for _, out := range def.Outputs {
			if changed(out) {
				by = append(by, "output "+out)
			}
		}
		for _, k := range def.Kinds {
			if slices.ContainsFunc(olds, func(old Comparison) bool { return kinds[k] != old.Kinds[k] }) {
				by = append(by, "kind "+k)
			}
		}
		if ruled[name] {
			by = append(by, "rule")
		}
		if len(by) > 0 {
			o.Effects = append(o.Effects, Fired{Name: name, By: by})
		}
	}
	return o, warnings, nil
}

// Plan says what a delivery will do when it is applied: the outputs it changes and the effects it
// runs.
type Plan struct {
	Outputs []string
	Effects []PlannedEffect
	Units   []PlannedUnit
}

// PlannedUnit combines all effects on one unit. A failed unit always restarts.
type PlannedUnit struct {
	Name, ActiveAction string
	StartIfInactive    bool
	Effects            []string
}

// PlannedEffect describes one effect. Actions is the same as text, for older clients.
type PlannedEffect struct {
	Name                  string
	FiredBy               []string
	Actions               []string
	Batch                 int
	After, SharedWith     []string
	Readiness, Executable string
	TimeoutSeconds        int
}

// PlanOf returns the plan for the outcome o with the effects of fx.
func PlanOf(fx Effects, o Outcome) (Plan, error) {
	p := Plan{Outputs: o.Outputs}
	var names []string
	fired := map[string][]string{}
	for _, f := range o.Effects {
		names = append(names, f.Name)
		fired[f.Name] = f.By
	}
	schedule, err := effects.PlanSchedule(fx.Defs, names)
	if err != nil {
		return Plan{}, err
	}
	owners := map[string][]string{}
	for _, effect := range schedule.Order() {
		d := fx.Defs[effect.Name]
		for _, unit := range slices.Concat(d.Reload, d.Restart) {
			if !slices.Contains(owners[unit], effect.Name) {
				owners[unit] = append(owners[unit], effect.Name)
			}
		}
		step := PlannedEffect{Name: effect.Name, FiredBy: fired[effect.Name], Batch: effect.Batch,
			After: effect.After, SharedWith: effect.SharedWith}
		if len(d.Run) > 0 {
			step.Executable = d.Run[0]
		}
		var steps []string
		if len(effect.After) != 0 {
			steps = append(steps, "after "+strings.Join(effect.After, ", "))
		}
		if len(effect.SharedWith) != 0 {
			steps = append(steps, "shares actions with "+strings.Join(effect.SharedWith, ", "))
		}
		if d.WaitFor != nil {
			step.Readiness, step.TimeoutSeconds = d.WaitFor.Description, d.WaitFor.TimeoutSeconds
			steps = append(steps, fmt.Sprintf("wait for %s (up to %ds)", d.WaitFor.Description, d.WaitFor.TimeoutSeconds))
		}
		step.Actions = append(steps, actions(d)...)
		p.Effects = append(p.Effects, step)
	}
	// PlanSchedule puts all requests for the same unit into one batch. Use the merged start flags
	// that the execution uses, also when a restart replaces a reload.
	a := effects.ActionsOf(fx.Defs, names)
	for _, unit := range slices.Sorted(maps.Keys(owners)) {
		action := "reload"
		if _, restart := slices.BinarySearch(a.Restart, unit); restart {
			action = "restart"
		}
		p.Units = append(p.Units, PlannedUnit{Name: unit, ActiveAction: action, StartIfInactive: a.Start[unit], Effects: owners[unit]})
	}
	return p, nil
}

// actions describes a single effect for older clients, without the arguments of its command.
func actions(d effects.Definition) []string {
	var out []string
	if len(d.Reload) > 0 {
		out = append(out, "reload "+strings.Join(d.Reload, " "))
	}
	if len(d.Run) > 0 {
		out = append(out, "run "+d.Run[0])
	}
	if len(d.Restart) > 0 {
		out = append(out, "restart "+strings.Join(d.Restart, " "))
	}
	return out
}
