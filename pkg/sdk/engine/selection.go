package engine

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PolicySelection identifies the policy that a run follows for a flavor, without the descriptor or
// the hooks themselves. Source is running, target, rollback or recovery. An empty digest and API
// version mean that no descriptor governs the run.
//
// Digests has the digest of each architecture's bundle, as "arm64=sha256:…,x86-64=sha256:…". It is
// empty if the architecture of a node or image is unknown. If the bundles differ, Digest is their
// common PolicyDigest.
type PolicySelection struct {
	Source     string `json:"source"`
	APIVersion string `json:"apiVersion"`
	Digest     string `json:"digest"`
	Digests    string `json:"digests,omitempty"`
}

func (p PolicySelection) String() string {
	switch {
	case p.Source == "":
		return "absent"
	case p.Digest == "":
		return p.Source + " (no descriptor)"
	case p.mixed():
		return p.Source + " " + p.APIVersion + " " + p.Digests
	default:
		return p.Source + " " + p.APIVersion + " " + p.Digest
	}
}

// mixed reports whether the selection covers several architectures.
func (p PolicySelection) mixed() bool { return strings.Contains(p.Digests, ",") }

// same reports whether now follows the recorded policy p, whatever their sources. now may lack
// architectures, because a resume may leave out finished nodes. Without Digests on both sides, all
// bundles must be the same.
func (p PolicySelection) same(now PolicySelection) bool {
	if p.APIVersion != now.APIVersion {
		return false
	}
	was, is := splitPairs(p.Digests), splitPairs(now.Digests)
	if len(was) == 0 || len(is) == 0 {
		return p.Digest == now.Digest
	}
	for a, digest := range is {
		if was[a] != digest {
			return false
		}
	}
	return true
}

// samePolicies refuses a resume whose policies differ from those that the run recorded. It must run
// before a new fence is taken. The interrupted record and its holds then stay as they are for an
// executor that can restore the old policy.
func samePolicies(old, planned *Record) error {
	if old.Policies == nil {
		return policyRefusal(old, "the run did not record its orchestration policy")
	}
	// A smaller plan may leave out a whole flavor. sameInputs separately refuses to leave out a
	// node with unfinished work. If the plan is not smaller, check the flavors of both records, so
	// that a lost selection is noticed.
	flavors := planned.Policies
	if len(planned.Policies) == 0 || len(planNodes(planned)) >= len(planNodes(old)) {
		flavors = maps.Clone(old.Policies)
		maps.Copy(flavors, planned.Policies)
	}
	for _, fl := range slices.Sorted(maps.Keys(flavors)) {
		was, now := old.Policies[fl], planned.Policies[fl]
		// Once an activation has been undone, the rollback target's contract may be readable for
		// the first time. It may replace the running image's policy only if it is the same policy.
		if old.Kind == KindRollback && planned.Kind == KindRollback &&
			was.Source == "running" && now.Source == "rollback" && was.same(now) {
			continue
		}
		if was.Source != now.Source || !was.same(now) {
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
