package rotation

import (
	"context"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// rotations runs the rotation of a target. There is one implementation for the cluster CA and the
// node issuer, one for rotations that a flavor's descriptor declares, and one for the generic
// rotation of a material.
type rotations interface {
	// CheckStart refuses to start a rotation that cannot run, for example if the cluster has none
	// of the nodes it needs. It runs before the rotation is saved. r.Rotation() then only has the
	// target, the accept phase and the materials it changes.
	CheckStart(ctx context.Context, r *Run) error
	// Converge does a bounded unit of work to bring the nodes to the phase of r.Rotation(), usually
	// through Run.Converge or Run.ConvergeInTurn. It returns the nodes that have not confirmed the
	// phase, and none once all did. It runs on every Step, even after the phase is applied.
	Converge(ctx context.Context, r *Run) ([]NodeWait, error)
	// Complete runs once every node confirmed the phase, before the phase is recorded as applied.
	// If that save fails, Complete runs again, so it must be safe to repeat.
	Complete(ctx context.Context, r *Run) error
	// FinishGuards returns the guards that still hold the finish, with Kind, Name and Overridable
	// set. The driver sets Target. With finishNow, an overridable hook guard is returned without
	// calling its hook. Its Hook is nil, and the driver passes it.
	FinishGuards(ctx context.Context, r *Run, finishNow bool) ([]Guard, error)
	// Finished returns what the end of a rotation of t leaves, for Finished.State and
	// Finished.Advice.
	Finished(t clustersecrets.Target) (state, advice string)
}

// rotatorOf returns the implementation that rotates t. b and d are the bundle and the declarations
// of t's cluster, and rot is the rotation in the secrets, if any.
//
// An image change may have dropped the materials of rot or moved them to another group. The
// rotation then continues generically with the materials in its record, whatever the descriptor
// declares now.
func rotatorOf(b *orchestration.Bundle, t clustersecrets.Target, d *materials.Declarations, rot *clustersecrets.Rotation) (rotations, error) {
	if t.IsCA() || t.IsNodeIssuer() {
		return caRotations{}, nil
	}
	names, err := t.Materials(d)
	if rot != nil && len(rot.Materials) > 0 && (err != nil || !slices.Equal(names, rot.Materials)) {
		return materialRotations{}, nil
	}
	if err != nil {
		return nil, err
	}
	switch dr, ok, err := descriptorRotationOf(b, t); {
	case err != nil:
		return nil, err
	case ok:
		return dr, nil
	}
	return materialRotations{}, nil
}
