package check

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// Due names each effect a delivery takes with what fired it, an output whose state changed, a kind
// whose documents did or a rule that holds, and the outputs that changed; an effect nothing fired
// is left out. PlanOf adds each effect's actions.
func TestDue(t *testing.T) {
	s := testSchemas(t)
	translate := func(text string) config.Redacted {
		docs, _, err := config.TranslateRedacted("n1", config.Redact(parse(t, text)), s, config.Target{Platform: "metal"})
		if err != nil {
			t.Fatal(err)
		}
		return docs
	}
	when, err := rules.CompileEffect("named", `config["demo.example.org/v1alpha1"].Demo.one.spec.name != oldConfig["demo.example.org/v1alpha1"].Demo.one.spec.name`)
	if err != nil {
		t.Fatal(err)
	}
	fx := Effects{Defs: map[string]effects.Definition{
		"demo":  {Outputs: []string{"demo"}, Restart: []string{"demo.service"}},
		"disks": {Kinds: []string{"SystemDisk"}, Restart: []string{"disks.service"}},
		"names": {Kinds: []string{"Demo"}, Reload: []string{"names.service"}, Run: []string{"/bin/true"}},
		"named": {When: when.When, Restart: []string{"a.service", "b.service"}},
	}, Rules: []*rules.EffectRule{when}}
	old := translate(base)
	kinds, err := config.KindHashes(old, s)
	if err != nil {
		t.Fatal(err)
	}
	f := &facts{}
	olds := []Comparison{{Documents: old, Facts: f, OldFacts: f, Outputs: map[string]outputs.State{"demo": {Files: "a"}}, Kinds: kinds}}
	d := Delivery{Node: "n1", Documents: translate(strings.Replace(base, "name: first", "name: second", 1)), Schemas: s, Outputs: map[string]outputs.State{"demo": {Files: "b"}}}
	o, warnings, err := Due(fx, d, olds)
	if err != nil || len(warnings) > 0 {
		t.Fatal(err, warnings)
	}
	want := Outcome{Outputs: []string{"demo"}, Effects: []Fired{
		{Name: "demo", By: []string{"output demo"}},
		{Name: "named", By: []string{"rule"}},
		{Name: "names", By: []string{"kind Demo"}},
	}}
	if !reflect.DeepEqual(o, want) {
		t.Errorf("outcome = %+v, want %+v", o, want)
	}
	plan, err := PlanOf(fx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Effects[2].Actions; !reflect.DeepEqual(got, []string{"reload names.service", "run /bin/true"}) {
		t.Errorf("names does %v", got)
	}
	if got := plan.Effects[1].Actions; !reflect.DeepEqual(got, []string{"restart a.service b.service"}) {
		t.Errorf("named does %v", got)
	}
}

// A delivery whose effects name no prerequisite plans them in one batch: in the order of their
// names, with what they share named.
func TestPlanOfAnUnorderedDelivery(t *testing.T) {
	plan, err := PlanOf(Effects{Defs: map[string]effects.Definition{
		"resolver": {Reload: []string{"resolver.service"}},
		"dns":      {Restart: []string{"resolver.service"}},
		"chrony":   {Run: []string{"reload-sources"}},
	}}, Outcome{Effects: []Fired{{Name: "chrony", By: []string{"output chrony"}}, {Name: "dns"}, {Name: "resolver"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []PlannedEffect{
		{Batch: 1, Executable: "reload-sources", Name: "chrony", FiredBy: []string{"output chrony"}, Actions: []string{"run reload-sources"}},
		{Batch: 1, SharedWith: []string{"resolver"}, Name: "dns", Actions: []string{"shares actions with resolver", "restart resolver.service"}},
		{Batch: 1, SharedWith: []string{"dns"}, Name: "resolver", Actions: []string{"shares actions with dns", "reload resolver.service"}},
	}
	if !reflect.DeepEqual(plan.Effects, want) {
		t.Fatalf("plan = %+v, want %+v", plan.Effects, want)
	}
}

func TestPlanShowsRuntimePrerequisitesAndReadiness(t *testing.T) {
	plan, err := PlanOf(Effects{Defs: map[string]effects.Definition{
		"resolver": {After: []string{"vrf"}, Run: []string{"reconcile", "private-argument"}, WaitFor: &effects.Readiness{
			Description: "VRF to exist", Argv: []string{"/nix/store/demo/bin/check-vrf"}, TimeoutSeconds: 15,
		}},
		"vrf": {Run: []string{"replace-vrf"}},
	}}, Outcome{Effects: []Fired{{Name: "resolver"}, {Name: "vrf"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []PlannedEffect{
		{Batch: 1, Executable: "replace-vrf", Name: "vrf", Actions: []string{"run replace-vrf"}},
		{Batch: 2, After: []string{"vrf"}, Readiness: "VRF to exist", TimeoutSeconds: 15, Executable: "reconcile", Name: "resolver", Actions: []string{"after vrf", "wait for VRF to exist (up to 15s)", "run reconcile"}},
	}
	if !reflect.DeepEqual(plan.Effects, want) {
		t.Fatalf("plan = %+v, want %+v", plan.Effects, want)
	}
}

// A dry run predicts the policy for each state without asking systemd. Compare
// that policy with the actual commands when the batch runs in each state.
func TestPlanUnitActions(t *testing.T) {
	const unit = "dns.service"
	for _, tc := range []struct {
		name, state string
		def         effects.Definition
		action      string
		start       bool
		commands    []string
	}{
		{"active reload", "active", effects.Definition{}, "reload", false, []string{"reload"}},
		{"inactive reload", "inactive", effects.Definition{}, "reload", false, nil},
		{"failed reload", "failed", effects.Definition{}, "reload", false, []string{"reset-failed", "restart"}},
		{"keep stopped", "inactive", effects.Definition{Restart: []string{unit}}, "restart", false, []string{"try-restart"}},
		{"start stopped", "inactive", effects.Definition{Restart: []string{unit}, Start: true}, "restart", true, []string{"restart"}},
		{"failed restart", "failed", effects.Definition{Restart: []string{unit}}, "restart", false, []string{"reset-failed", "restart"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defs := map[string]effects.Definition{"base": {Reload: []string{unit}}, "unrelated": {Restart: []string{unit}, Start: true}}
			due := []string{"base"}
			fired := []Fired{{Name: "base"}}
			if len(tc.def.Restart) > 0 {
				// A second effect requests a restart without permitting a start.
				defs["fallback"] = effects.Definition{Restart: []string{unit}}
				due = append(due, "fallback")
				fired = append(fired, Fired{Name: "fallback"})
				defs["override"] = tc.def
				due = append(due, "override")
				fired = append(fired, Fired{Name: "override"})
			}
			plan, err := PlanOf(Effects{Defs: defs}, Outcome{Effects: fired})
			if err != nil {
				t.Fatal(err)
			}
			want := []PlannedUnit{{Name: unit, ActiveAction: tc.action, StartIfInactive: tc.start, Effects: due}}
			if !reflect.DeepEqual(plan.Units, want) {
				t.Fatalf("units = %+v, want %+v", plan.Units, want)
			}
			schedule, err := effects.PlanSchedule(defs, due)
			if err != nil {
				t.Fatal(err)
			}
			r := &tooltest.Runner{Rules: []tooltest.Rule{{Prefix: "systemctl show --property=ActiveState", Out: tc.state + "\n"}}}
			if _, err = schedule.Apply(t.Context(), r, defs, nil, nil); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, call := range r.Calls {
				if !strings.HasPrefix(call, "systemctl show ") {
					got = append(got, call)
				}
			}
			var commands []string
			for _, verb := range tc.commands {
				commands = append(commands, "systemctl "+verb+" "+unit)
			}
			if !slices.Equal(got, commands) {
				t.Errorf("commands = %v, want %v", got, commands)
			}
		})
	}
}
