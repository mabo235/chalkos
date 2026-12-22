package rotation

import (
	"context"
	"errors"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
)

// ErrConflict is returned by a Store's Save if the stored secrets changed since the Load that
// returned the version. The Step then saved nothing, and the next Step loads again.
var ErrConflict = errors.New("the stored secrets changed since they were loaded")

// Transition says what a save changes in the recorded rotation.
type Transition string

const (
	// TransitionNone does not change the phase. The record of a late switch uses it.
	TransitionNone Transition = ""
	// TransitionBegin starts a rotation in its accept phase.
	TransitionBegin Transition = "begin"
	// TransitionApplied records that every node confirmed the phase the rotation is in.
	TransitionApplied Transition = "applied"
	// TransitionSwitch, TransitionRefresh and TransitionFinish move the rotation to that phase.
	TransitionSwitch  Transition = "switch"
	TransitionRefresh Transition = "refresh"
	TransitionFinish  Transition = "finish"
	// TransitionEnd removes a rotation once every node confirmed its finish.
	TransitionEnd Transition = "end"
)

// Store keeps a cluster's secrets with a version that changes on every save. Examples are a secrets
// file that one process holds locked, or a Kubernetes Secret with its resourceVersion.
//
// A Step calls Save only after its own Load, so a store may pass data of its own from Load to Save.
// The Step may Load again in between, to check the version before a delivery. Only one Driver may
// step a Store at a time (see Driver), because the version protects a Save but not the deliveries
// made before it.
type Store interface {
	// Load returns the stored secrets and their version, which Save compares. The secrets must not
	// share memory with the store, so that the caller may change them.
	Load(ctx context.Context) (s clustersecrets.Secrets, version string, err error)
	// Save stores s if the stored version is still version. Otherwise it returns an error that
	// wraps ErrConflict. t says what s changes in the rotation, so that a store can write a record
	// of its own in the same update. A Cluster API provider can record the running rotation at
	// TransitionBegin and its outcome at TransitionEnd, for example.
	Save(ctx context.Context, s clustersecrets.Secrets, version string, t Transition) error
}
