package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterRun is the record of the cluster's last run. It contains a summary for kubectl and the
// engine's own record, from which a run can resume. The controller writes it. Any other executor
// that holds the cluster's Lease may write it too, but chalkctl does not take the Lease yet. It
// contains no Secret values: before saving, the writer redacts the values of the cluster's Secret
// documents from every line.
type ClusterRun struct {
	// ID identifies the run, such as prod-20261208-42. It is empty while the record only contains
	// the token the last command took.
	// +optional
	ID string `json:"id,omitempty"`
	// Kind is what the run does: deliver, upgrade, rollback or reboot.
	// +optional
	Kind string `json:"kind,omitempty"`
	// Executor is who last ran it, such as controller/chalkos-controller-6d9f7-x2kq8 or
	// chalkctl/alice@x1.
	// +optional
	Executor string `json:"executor,omitempty"`
	// Fence is the run's token, such as prod/42: the cluster and the generation that every node
	// accepted from it.
	// +optional
	Fence string `json:"fence,omitempty"`
	// State is the state of the run: Running, Paused, Stopped, Failed, Fenced, Succeeded or
	// RolledBack.
	// +optional
	State string `json:"state,omitempty"`
	// Reason explains the state of a run that is not Running. For example, it is requested for a
	// run that was asked to stop, or the newer token that fenced the run out.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Started is when the run started.
	// +optional
	Started *metav1.Time `json:"started,omitempty"`
	// Updated is when the record was last saved.
	// +optional
	Updated *metav1.Time `json:"updated,omitempty"`
	// Target is the digest of the desired images and config versions that the controller planned
	// the run from. If the cluster's target changes, the controller stops the run at its next safe
	// point and plans a new one. Empty for a run started by chalkctl.
	// +optional
	Target string `json:"target,omitempty"`
	// Current are the nodes the run is working on now.
	// +optional
	Current []string `json:"current,omitempty"`
	// Last is the last line of the run's trail. The full trail is in the writer's log.
	// +optional
	Last string `json:"last,omitempty"`
	// Version changes with every save of Record. A writer may only save over the version it read.
	// +optional
	Version int64 `json:"version,omitempty"`
	// Record is the engine's run record, in the schema engine.chalkos.dev/v1alpha2.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Record *apiextensionsv1.JSON `json:"record,omitempty"`
}

// MachineUpdate is the node's state in its cluster's run, from the run's record.
type MachineUpdate struct {
	// Run is the ID of the run.
	Run string `json:"run"`
	// Delivery is how the run changes the node: live if only the config changes, reboot for an
	// image.
	// +optional
	Delivery string `json:"delivery,omitempty"`
	// State is the node's state in the run, such as Pending, Staging, Rebooting, Trial or Done.
	State string `json:"state"`
	// Step is the ensure step the node is in, such as ensure-booted.
	// +optional
	Step string `json:"step,omitempty"`
	// Dispatched is when the run sent the node its last change.
	// +optional
	Dispatched *metav1.Time `json:"dispatched,omitempty"`
	// Error is why the node failed in the run.
	// +optional
	Error string `json:"error,omitempty"`
}

// ResolvedImage is an image in a cluster's catalogue, pinned to a digest. The controller resolves
// an image's reference once and upgrades to that digest. If the tag moves later, the controller
// reports it, but keeps the pinned digest until the operator asks it to resolve the reference
// again.
type ResolvedImage struct {
	// Reference is the reference the digest was resolved from, such as
	// ghcr.io/example/node-metal:v1.
	Reference string `json:"reference"`
	// Digest is the digest of the image's manifest at that reference, such as sha256:3f1c….
	Digest string `json:"digest"`
	// ResolvedAt is when the controller resolved the reference.
	// +optional
	ResolvedAt *metav1.Time `json:"resolvedAt,omitempty"`
}
