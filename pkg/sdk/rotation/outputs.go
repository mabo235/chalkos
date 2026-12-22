package rotation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/sdk/operation"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// Outputs lists the outputs derived from a cluster's materials that the caller tracks, such as the
// controller's Operations or chalkctl's record of outputs.
type Outputs interface {
	// Derived returns the tracked outputs derived from any of the named materials, with the
	// versions that their last successful run recorded.
	Derived(ctx context.Context, materials []string) ([]TrackedOutput, error)
}

// TrackedOutput is one tracked output, or the outputs of one run.
type TrackedOutput struct {
	// ID identifies the output to the operator, as "Operation site/alice-kubeconfig" or a file's
	// path.
	ID string
	// Operation is "<flavor>/<operation>".
	Operation string
	Materials []operation.MaterialVersion
	// Expires is when its certificate expires. Zero for an output without a certificate.
	Expires time.Time
	// Refresh says how to refresh it: a chalkctl command, or "the controller runs it again".
	Refresh string
}

// StaleOutput is a tracked output that a guard waits for. Changed lists the materials that made it
// stale.
type StaleOutput struct {
	TrackedOutput
	Changed []string
}

// outputsGuard returns a guard for the outputs that were made before every node accepted the new
// values. They only trust the old value or were issued by it, and the finish stops trusting it.
//
// An output no longer holds the guard once its versions match the secrets, its certificate expired,
// or the caller stops tracking it. The result is nil if no output is stale or outputs is nil. It is
// also nil for the rotations of the cluster CA and the node issuer, which change no material.
func outputsGuard(ctx context.Context, r *Run, outputs Outputs) (*Guard, error) {
	names := r.Rotation().Materials
	if outputs == nil || len(names) == 0 {
		return nil, nil
	}
	tracked, err := outputs.Derived(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("the outputs derived from %s: %w", strings.Join(names, ", "), err)
	}
	// Only ask for the versions of materials that the outputs recorded. Outputs derive from an
	// x509-ca or a signing key, but a rotation may also change materials of other types, which have
	// no version.
	var recorded []string
	for _, o := range tracked {
		for _, v := range o.Materials {
			if slices.Contains(names, v.Name) {
				recorded = append(recorded, v.Name)
			}
		}
	}
	if len(recorded) == 0 {
		return nil, nil
	}
	now, err := operation.Versions(r.Secrets(), recorded)
	if err != nil {
		return nil, err
	}
	var stale []StaleOutput
	for _, o := range tracked {
		if !o.Expires.IsZero() && !time.Now().Before(o.Expires) {
			continue
		}
		if changed := operation.Changed(only(o.Materials, names), now); len(changed) > 0 {
			stale = append(stale, StaleOutput{o, changed})
		}
	}
	if len(stale) == 0 {
		return nil, nil
	}
	verb := "were"
	if len(stale) == 1 {
		verb = "was"
	}
	return &Guard{Kind: GuardOutputs, Name: "outputs", Overridable: true, Outputs: stale,
		Reason: fmt.Sprintf("%s derived from %s %s issued by the old value, which the finish stops trusting",
			strs.Count(len(stale), "output"), strings.Join(changedOf(stale), ", "), verb)}, nil
}

// only returns the versions in vs that belong to the named materials.
func only(vs []operation.MaterialVersion, names []string) []operation.MaterialVersion {
	return slices.DeleteFunc(slices.Clone(vs), func(v operation.MaterialVersion) bool { return !slices.Contains(names, v.Name) })
}

// changedOf returns the materials that made the outputs stale, sorted and without duplicates.
func changedOf(stale []StaleOutput) []string {
	var out []string
	for _, s := range stale {
		out = append(out, s.Changed...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
