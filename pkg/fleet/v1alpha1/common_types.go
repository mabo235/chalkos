package v1alpha1

// LabelCluster is the label that names the cluster an object belongs to. The controller sets it on
// a Machine, to its pool's cluster, and on the Secret of a cluster's managed secrets store.
const LabelCluster = "fleet.chalkos.dev/cluster"

// AnnotationRelease on a paused Cluster, or on a Provision, makes the chalkos controller let go of
// it. The controller then no longer reads or changes the nodes, and deleting the objects removes no
// node and no infrastructure. Removing the annotation makes the controller manage the objects
// again.
const AnnotationRelease = "fleet.chalkos.dev/release"

// Condition types of the objects.
const (
	// ConditionReady is the overall state of a Cluster or Machine.
	ConditionReady = "Ready"
	// ConditionUpToDate says whether a Machine runs its desired image and config.
	ConditionUpToDate = "UpToDate"
	// ConditionAddressKnown says whether there is an address where a Machine's chalkd answers.
	ConditionAddressKnown = "AddressKnown"
	// ConditionInstalled says whether chalkos is installed on a Machine.
	ConditionInstalled = "Installed"
	// ConditionProgressing says whether a run is changing the cluster's nodes, and if not, why.
	ConditionProgressing = "Progressing"
	// ConditionStale is set on an Operation that ran a flavor operation whose outputs derive from
	// the cluster's materials. It is True once a rotation changed one of those materials.
	ConditionStale = "Stale"
	// ConditionInitialized says whether the cluster's bootstrap is recorded in the secrets store.
	ConditionInitialized = "Initialized"
	// ConditionReleased says whether the controller has let go of a Cluster or a Provision that has
	// AnnotationRelease.
	ConditionReleased = "Released"
)

// LocalRef names an object in the same namespace.
type LocalRef struct {
	// Name of the object.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ConfigRef names a MachineConfig, in the namespace or in the cluster files. A cluster, pool or
// machine gets its documents.
type ConfigRef struct {
	// Name of the MachineConfig.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// RotationPolicy says whether the controller rotates material when it enters its renewal window.
type RotationPolicy struct {
	// Auto rotates material in its renewal window without an operator's request.
	Auto bool `json:"auto"`
}

// Rollout holds defaults for runs. A cluster sets them and a pool can narrow them. The smaller
// maxUnavailable and the shorter trial apply, and disruption is allowed only if both allow it.
type Rollout struct {
	// MaxUnavailable is how many nodes an upgrade takes down at once.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxUnavailable int32 `json:"maxUnavailable,omitempty"`
	// StopOnFailure is whether a run stops at its first failure.
	// +optional
	StopOnFailure *bool `json:"stopOnFailure,omitempty"`
	// Trial is how long an applied config is on trial, a duration such as 10m.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Trial string `json:"trial,omitempty"`
	// AllowDisruption says whether a gate that disrupts the workloads may be passed, for example by
	// a reboot that costs a cluster its quorum. It applies to runs and to a disrupt Operation's
	// hold of a node.
	// +optional
	AllowDisruption bool `json:"allowDisruption,omitempty"`
}
