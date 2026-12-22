package engine

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PolicySelection identifies the policy followed for a flavor without storing
// descriptor or hook payloads. Source is running, target, rollback or recovery.
// Empty digest and API version mean no descriptor governs the run.
type PolicySelection struct {
	Source     string `json:"source"`
	APIVersion string `json:"apiVersion"`
	Digest     string `json:"digest"`
}

func (p PolicySelection) String() string {
	switch {
	case p.Source == "":
		return "absent"
	case p.Digest == "":
		return p.Source + " (no descriptor)"
	default:
		return p.Source + " " + p.APIVersion + " " + p.Digest
	}
}

// samePolicies runs before taking a fence. A refusal must leave the interrupted
// record and its holds intact for an executor that can restore the old policy.
func samePolicies(old, planned *Record) error {
	if old.Policies == nil {
		return policyRefusal(old, "the run did not record its orchestration policy")
	}
	// A smaller plan may omit a whole flavor. sameInputs independently
	// refuses any omitted node with unfinished work. Keep checking both
	// maps for an unchanged scope so losing a selection cannot pass silently.
	flavors := planned.Policies
	if len(planned.Policies) == 0 || len(planNodes(planned)) >= len(planNodes(old)) {
		flavors = maps.Clone(old.Policies)
		maps.Copy(flavors, planned.Policies)
	}
	for _, fl := range slices.Sorted(maps.Keys(flavors)) {
		was, now := old.Policies[fl], planned.Policies[fl]
		// An undone activation can expose the rollback target's contract for
		// the first time. Only the same policy may replace the running fallback.
		if old.Kind == KindRollback && planned.Kind == KindRollback &&
			was.Source == "running" && now.Source == "rollback" &&
			was.Digest == now.Digest && was.APIVersion == now.APIVersion {
			continue
		}
		if was != now {
			return policyRefusal(old, fmt.Sprintf("orchestration policy for %s changed from %s to %s", cmp.Or(fl, "unflavored"), was, now))
		}
	}
	return nil
}

func policyRefusal(old *Record, why string) error {
	var held []string
	for name, n := range planNodes(old) {
		if n != nil && (n.Held || n.State == Holding) {
			held = append(held, name)
		}
	}
	slices.Sort(held)
	action := "review the run and replan without --resume"
	if len(held) > 0 {
		action = "resolve outstanding holds on " + strings.Join(held, ", ") + " before replanning without --resume"
	}
	return fmt.Errorf("cannot resume run %s: %s; %s", old.ID, why, action)
}
