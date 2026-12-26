package rotation

import (
	"context"
	"fmt"
	"slices"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// materialRotations rotates a material or group for which the flavor's descriptor declares no
// rotation. Every phase delivers each holder its materials as the secrets have them at that point,
// one holder at a time. There are no guards.
//
// Accept adds the new value as accepted. Switch makes it the current one and keeps accepting the
// old one. Refresh gives a new leaf to the nodes that hold only a leaf of the material. Finish drops
// the old value.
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

// holders returns the participating nodes that receive a material of the rotation, or a leaf issued
// from one, and for which keep returns true. They are in the order the caller passed.
func (r *Run) holders(keep func(name string) bool) ([]string, error) {
	var holders []string
	for _, n := range r.Nodes() {
		if !keep(n.Name) {
			continue
		}
		ms, err := r.cut(n)
		if err != nil {
			return nil, err
		}
		if material, leaves := r.rotated(n, ms); material || len(leaves) > 0 {
			holders = append(holders, n.Name)
		}
	}
	return holders, nil
}

// rotated reports whether the node's materials ms include one of the rotation, and returns the
// names of the leaves in ms that are issued from one.
func (r *Run) rotated(n Node, ms *nodev1.Materials) (material bool, leaves []string) {
	names := r.Rotation().Materials
	for _, m := range ms.GetMaterials() {
		if m.GetType() != string(materials.Leaf) {
			material = material || slices.Contains(names, m.GetName())
		} else if slices.Contains(names, n.Declarations.Leaves[m.GetName()].From) {
			leaves = append(leaves, m.GetName())
		}
	}
	return material, leaves
}

// leavesRenewed checks, from the refresh phase on, that the node's leaves of the rotation's
// materials were issued after the switch, and so by the new CA.
//
// It only checks a node that holds no material of the rotation itself. On any other node, a
// material with the digest of the secrets shows that the leaves are new too, because they came in
// the same delivery.
func (r *Run) leavesRenewed(n Node, cut *nodev1.Materials, st *nodev1.MaterialsStatus) error {
	rot := r.Rotation()
	if rot.Phase != clustersecrets.PhaseRefresh && rot.Phase != clustersecrets.PhaseFinish {
		return nil
	}
	material, leaves := r.rotated(n, cut)
	if material {
		return nil
	}
	// Certificates have times in whole seconds.
	switched := rot.Switched.Truncate(time.Second)
	for _, m := range st.GetMaterials() {
		if slices.Contains(leaves, m.GetName()) && m.GetNotBefore().AsTime().Add(pki.ClockSkew).Before(switched) {
			return fmt.Errorf("its leaf %s was issued before the switch", m.GetName())
		}
	}
	return nil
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
