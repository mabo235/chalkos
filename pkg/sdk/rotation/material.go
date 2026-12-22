package rotation

import (
	"context"
	"slices"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
)

// materialRotations rotates a material or group for which the flavor's descriptor declares no
// rotation. Every phase delivers each holder its materials as the secrets have them at that point,
// one holder at a time. There are no guards.
//
// Accept adds the new value as accepted. Switch makes it the current one and keeps accepting the
// old one. Refresh delivers again. Finish drops the old value.
type materialRotations struct{}

var _ rotations = materialRotations{}

func (materialRotations) CheckStart(context.Context, *Run) error { return nil }

// Converge delivers the materials to the holders, one at a time, until each reports what the
// secrets have now.
func (materialRotations) Converge(ctx context.Context, r *Run) ([]NodeWait, error) {
	holders, err := r.holders(func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	return r.ConvergeInTurn(ctx, holders, materialConvergence(r), func(context.Context, string) *NodeWait { return nil }), nil
}

// holders returns the participating nodes that receive a material of the rotation and for which
// keep returns true, in the order the caller passed.
func (r *Run) holders(keep func(name string) bool) ([]string, error) {
	rot := r.Rotation()
	var holders []string
	for _, n := range r.Nodes() {
		if !keep(n.Name) {
			continue
		}
		ms, err := r.cut(n)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(ms.GetMaterials(), func(m *nodev1.Material) bool { return slices.Contains(rot.Materials, m.GetName()) }) {
			holders = append(holders, n.Name)
		}
	}
	return holders, nil
}

// materialConvergence is the Convergence of a holder that has to hold its materials as the secrets
// have them now, with its granted units restarted.
func materialConvergence(r *Run) Convergence {
	return Convergence{
		What:    "to hold its materials as the secrets have them",
		Done:    "%s holds its materials as the secrets have them",
		Deliver: r.DeliverMaterials,
		Check: func(_ context.Context, name string, st *nodev1.StatusResponse) error {
			return holds(r, name, st)
		},
	}
}

func (materialRotations) Complete(context.Context, *Run) error { return nil }

func (materialRotations) FinishGuards(context.Context, *Run, bool) ([]Guard, error) { return nil, nil }

func (materialRotations) Finished(clustersecrets.Target) (string, string) {
	return "every holder has the new value only", ""
}
