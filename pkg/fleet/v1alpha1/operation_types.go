package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RotateOperation rotates the cluster's CA, its node issuer, or a material or group of materials
// that the cluster's images declare, like chalkctl rotate <cluster>/<target>.
// +kubebuilder:validation:XValidation:rule="self.target == oldSelf.target",message="a rotation's target cannot change; create another Operation"
// +kubebuilder:validation:XValidation:rule="!oldSelf.?finishNow.orValue(false) || self.?finishNow.orValue(false)",message="finishNow cannot be unset once set"
type RotateOperation struct {
	// Target is what to rotate: ca for the cluster CA, node-issuer for its node issuer, or a
	// material or group of materials the cluster's images declare. It is the part after
	// "<cluster>/" in chalkctl rotate.
	// +kubebuilder:validation:MinLength=1
	Target string `json:"target"`
	// FinishNow finishes without waiting for guards that can be overridden, such as old client
	// certificates of the cluster CA or outputs that are not refreshed yet. It can be set at any
	// time, including at creation, and cannot be unset. It never removes an old value that data
	// still needs, because a guard that protects data cannot be overridden.
	// +optional
	FinishNow bool `json:"finishNow,omitempty"`
}

// RevokeOperation revokes the certificates of a name that were issued before the Operation runs, or
// retires the name for good, like chalkctl node revoke.
type RevokeOperation struct {
	// Name is the node's or client's name, as in its certificates.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Reason is why the name was revoked. It is kept with the cutoff.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Retire retires the name for good. No certificate is ever issued for it again, and the
	// cluster's own software refuses it too. A retired name cannot be restored.
	// +optional
	Retire bool `json:"retire,omitempty"`
}

// NameOperation is an operation on one node, identified by the name in its certificates.
type NameOperation struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// PruneRevokedOperation drops the cutoffs for which all affected certificates have expired.
type PruneRevokedOperation struct{}

// RenewOperation issues new node certificates to nodes of the cluster from its node issuer, whether
// or not they are due.
// +kubebuilder:validation:XValidation:rule="self.?all.orValue(false) != (self.?nodes.orValue([]).size() > 0)",message="name nodes or set all, not both"
type RenewOperation struct {
	// Nodes are the nodes to renew.
	// +optional
	Nodes []string `json:"nodes,omitempty"`
	// All renews every node of the cluster. This is needed after a rotation of the node issuer if
	// the nodes do not renew their certificates themselves.
	// +optional
	All bool `json:"all,omitempty"`
}

// OperationOutput is where an output of a flavor's operation goes: a Secret the Operation owns, or
// the Operation's status. A credential can only go to a Secret.
// +kubebuilder:validation:XValidation:rule="has(self.secret) != has(self.status)",message="an output goes to a secret or to the status"
type OperationOutput struct {
	// Secret names the Secret the output is written to, under the output's name. The Operation
	// owns it, so deleting the Operation deletes the Secret.
	// +optional
	Secret *LocalRef `json:"secret,omitempty"`
	// Status writes the output into status.outputs.
	// +optional
	Status *OutputToStatus `json:"status,omitempty"`
}

// OutputToStatus writes an output into the Operation's status.
type OutputToStatus struct{}

// RunOperation runs an operation that the descriptor of the cluster's images declares, like
// chalkctl run.
type RunOperation struct {
	// Operation is "<flavor>/<operation>", such as kubernetes/kubeconfig.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Operation string `json:"operation"`
	// Args are the operation's arguments by name. Arguments that are left out take their defaults.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Args *apiextensionsv1.JSON `json:"args,omitempty"`
	// Outputs say where each output of the operation goes. Every output the operation declares must
	// be listed.
	// +optional
	Outputs map[string]OperationOutput `json:"outputs,omitempty"`
}

// OperationSpec is what an Operation does on its cluster. Exactly one kind of operation is set.
//
// +kubebuilder:validation:XValidation:rule="[has(self.rotate), has(self.revoke), has(self.unrevoke), has(self.pruneRevoked), has(self.remove), has(self.renew), has(self.run), has(self.disrupt)].filter(x, x).size() == 1",message="an Operation does exactly one of rotate, revoke, unrevoke, pruneRevoked, remove, renew, run and disrupt"
// +kubebuilder:validation:XValidation:rule="self.clusterRef == oldSelf.clusterRef",message="clusterRef cannot change"
// +kubebuilder:validation:XValidation:rule="has(self.rotate) ? has(oldSelf.rotate) : self == oldSelf",message="an Operation's request cannot change, apart from a rotation's finishNow; create another Operation"
type OperationSpec struct {
	// ClusterRef names the cluster the Operation acts on. The Operation takes that cluster's Lease.
	ClusterRef LocalRef `json:"clusterRef"`
	// +optional
	Rotate *RotateOperation `json:"rotate,omitempty"`
	// +optional
	Revoke *RevokeOperation `json:"revoke,omitempty"`
	// Unrevoke drops a name's cutoff. This is not possible for a retired name.
	// +optional
	Unrevoke *NameOperation `json:"unrevoke,omitempty"`
	// +optional
	PruneRevoked *PruneRevokedOperation `json:"pruneRevoked,omitempty"`
	// Remove runs the remove phase of the cluster's descriptor for the node and retires its name.
	// The controller creates such an Operation when an installed Machine is deleted.
	// +optional
	Remove *NameOperation `json:"remove,omitempty"`
	// +optional
	Renew *RenewOperation `json:"renew,omitempty"`
	// +optional
	Run *RunOperation `json:"run,omitempty"`
	// Disrupt holds the node for an interruption in place that its Machine's disrupt request asks
	// for. It takes the steps of a reboot but leaves the reboot itself to the infrastructure. The
	// controller creates such an Operation with the name <machine>-disrupt.
	// +optional
	Disrupt *NameOperation `json:"disrupt,omitempty"`
}

// OperationPhase is the phase an Operation is in.
// +kubebuilder:validation:Enum=Pending;Running;Paused;Succeeded;Failed
type OperationPhase string

const (
	// OperationPending means waiting to start: for the cluster's Lease, for an older Operation of
	// the cluster, or for the end of a rotation recorded in the store.
	OperationPending OperationPhase = "Pending"
	// OperationRunning means holding the cluster's Lease and acting on its nodes.
	OperationRunning OperationPhase = "Running"
	// OperationPaused means that the Lease is not held. Either a rotation waits at its finish
	// guards, or the Operation waits to be tried again.
	OperationPaused OperationPhase = "Paused"
	// OperationSucceeded and OperationFailed are final.
	OperationSucceeded OperationPhase = "Succeeded"
	OperationFailed    OperationPhase = "Failed"
)

// RotationGuardKind is the kind of event a guard waits for.
// +kubebuilder:validation:Enum=Time;Hook;Outputs
type RotationGuardKind string

const (
	// GuardTime passes on its own at Until.
	GuardTime RotationGuardKind = "Time"
	// GuardHook passes once a hook of the cluster's flavor answers OK.
	GuardHook RotationGuardKind = "Hook"
	// GuardOutputs passes once every output derived from the rotated materials is refreshed.
	GuardOutputs RotationGuardKind = "Outputs"
)

// RotationGuard is something a rotation must wait for before it can finish.
type RotationGuard struct {
	Kind RotationGuardKind `json:"kind"`
	// Name identifies the guard within its rotation: clientCertificates, finishAfter, outputs, or
	// the name the flavor gives a Hook guard.
	Name string `json:"name"`
	// Reason describes what the guard waits for.
	Reason string `json:"reason"`
	// Until is when a Time guard passes on its own.
	// +optional
	Until *metav1.Time `json:"until,omitempty"`
	// Overridable is set if spec.rotate.finishNow skips the guard.
	// +optional
	Overridable bool `json:"overridable,omitempty"`
	// Answer is a Hook guard's last answer: RETRY, DENIED <reason> or UNANSWERED.
	// +optional
	Answer string `json:"answer,omitempty"`
	// Outputs are the stale outputs an Outputs guard waits for, each as "Operation
	// <namespace>/<name>" or a file's path.
	// +optional
	Outputs []string `json:"outputs,omitempty"`
	// Overdue is set once the guard has held longer than the flavor expects.
	// +optional
	Overdue bool `json:"overdue,omitempty"`
}

// OperationRotation is the rotation an Operation runs, as recorded in the cluster's store.
type OperationRotation struct {
	// Target is the rotation's target in the form chalkctl rotate uses: <cluster>/<name>.
	Target string `json:"target"`
	// Begun is when the rotation began; unset before that.
	// +optional
	Begun *metav1.Time `json:"begun,omitempty"`
	// Phase is the phase the rotation is in: accept, switch, refresh or finish.
	// +optional
	Phase string `json:"phase,omitempty"`
	// Applied is set once every node has confirmed the phase.
	// +optional
	Applied bool `json:"applied,omitempty"`
	// Guards are what the rotation must wait for before it can finish.
	// +optional
	Guards []RotationGuard `json:"guards,omitempty"`
	// Asked is when the guards were last checked.
	// +optional
	Asked *metav1.Time `json:"asked,omitempty"`
	// Waiting lists the nodes that have not confirmed the phase, each as "<node>: waiting for
	// <what>".
	// +optional
	Waiting []string `json:"waiting,omitempty"`
	// Finished describes what the rotation left behind and what the operator still has to do.
	// +optional
	Finished string `json:"finished,omitempty"`
}

// OperationRevocation is what a change of the cluster's lists did. The controller writes it before
// it writes the lists, so that a resumed Operation uses the same cutoff.
type OperationRevocation struct {
	// IssuedBefore is the cutoff of a revocation.
	// +optional
	IssuedBefore *metav1.Time `json:"issuedBefore,omitempty"`
	// Pruned are the names a prune dropped.
	// +optional
	Pruned []string `json:"pruned,omitempty"`
	// TrustFrom and TrustTo are the cluster's trust generation before and after the change.
	TrustFrom int64 `json:"trustFrom"`
	// +optional
	TrustTo int64 `json:"trustTo,omitempty"`
	// Pushed is the number of nodes that took the new trust. Unreachable lists those that did not
	// answer. They get it with their next delivery.
	// +optional
	Pushed int32 `json:"pushed,omitempty"`
	// +optional
	Unreachable []string `json:"unreachable,omitempty"`
	// Pending is set if the cluster's flavor did not take the revocation. The flavor's next run
	// tries it again.
	// +optional
	Pending bool `json:"pending,omitempty"`
}

// OperationDisruption is the state of a disruption.
type OperationDisruption struct {
	// Record is the engine's record of the disruption run, like status.run.record of a Cluster.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Record *apiextensionsv1.JSON `json:"record,omitempty"`
	// Version changes with every save of Record. A writer may only save over the version it read,
	// as with status.run.version of a Cluster.
	// +optional
	Version int64 `json:"version,omitempty"`
	// Approved is when the node was handed over. Returned is when its request was cleared after
	// that.
	// +optional
	Approved *metav1.Time `json:"approved,omitempty"`
	// +optional
	Returned *metav1.Time `json:"returned,omitempty"`
}

// OperationOutputStatus says where an output went: the Secret, or the value itself.
type OperationOutputStatus struct {
	// +optional
	SecretRef *LocalRef `json:"secretRef,omitempty"`
	// Value is the value of an output written into the status. It is never a credential.
	// +optional
	Value string `json:"value,omitempty"`
}

// OperationRetry describes the last failed attempt, which the controller will try again.
type OperationRetry struct {
	// At is when it failed.
	At metav1.Time `json:"at"`
	// Error is why it failed, with secrets redacted.
	Error string `json:"error"`
}

// MaterialVersion is the version of one managed material that a flavor operation's run read. Issuer
// is the SHA-256 fingerprint of the value it issued from or signed with. Trust holds the
// fingerprints of the values trusted for the material. Each is "sha256:" and 12 hex digits.
type MaterialVersion struct {
	Name   string   `json:"name"`
	Issuer string   `json:"issuer"`
	Trust  []string `json:"trust"`
}

// OperationStatus is the state of an Operation.
type OperationStatus struct {
	// ObservedGeneration is the generation of the spec the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Operation describes what the Operation does, such as "rotate prod/ca" or "revoke cp2 on
	// prod".
	// +optional
	Operation string `json:"operation,omitempty"`
	// +optional
	Phase OperationPhase `json:"phase,omitempty"`
	// Executor is who runs the Operation, as controller/<pod>/<operation>.
	// +optional
	Executor string `json:"executor,omitempty"`
	// Fence is the last token the Operation took on the cluster's nodes, such as prod/43.
	// +optional
	Fence string `json:"fence,omitempty"`
	// Started is when the Operation first started, and Finished is when it ended.
	// +optional
	Started *metav1.Time `json:"started,omitempty"`
	// +optional
	Finished *metav1.Time `json:"finished,omitempty"`
	// Last is the last line of the Operation's trail. The full trail is in the controller's log.
	// +optional
	Last string `json:"last,omitempty"`
	// Retry is the last failed attempt, while the controller waits to try again.
	// +optional
	Retry *OperationRetry `json:"retry,omitempty"`
	// +optional
	Rotation *OperationRotation `json:"rotation,omitempty"`
	// +optional
	Revocation *OperationRevocation `json:"revocation,omitempty"`
	// +optional
	Disruption *OperationDisruption `json:"disruption,omitempty"`
	// Renewed lists the nodes whose certificates the Operation renewed.
	// +optional
	Renewed []string `json:"renewed,omitempty"`
	// Outputs say where the outputs of a flavor operation went, by name.
	// +optional
	Outputs map[string]OperationOutputStatus `json:"outputs,omitempty"`
	// Materials are the versions of the materials that a flavor operation's outputs derive from, as
	// read by its last successful run. The condition Stale compares them with the cluster's current
	// ones.
	// +optional
	Materials []MaterialVersion `json:"materials,omitempty"`
	// Expires is when the first of the certificates issued by the last successful run expires.
	// +optional
	Expires *metav1.Time `json:"expires,omitempty"`
	// Refreshed is when the controller last repeated the operation because of stale outputs.
	// +optional
	Refreshed *metav1.Time `json:"refreshed,omitempty"`
	// Conditions are the Operation's conditions. Progressing explains its current phase. Stale is
	// set on a flavor operation whose outputs derive from the cluster's materials, and says whether
	// a rotation made them stale.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Operation is a one-off request on a cluster. It can rotate the cluster's CA, its node issuer or a
// material; revoke, retire or unrevoke a name; prune the revocation list; remove a node; renew node
// certificates; run an operation of the cluster's flavor; or hold a node for a disruption. The
// controller runs each Operation once, under the cluster's Lease. To run one again, create another.
// The exception is a flavor operation whose outputs derive from the cluster's materials: the
// controller repeats it when they go stale. The permission to create each kind is checked against
// the virtual subresource operations/core.<kind> or operations/<flavor>.<operation>.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=cop,categories=chalkos
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.clusterRef.name`
// +kubebuilder:printcolumn:name="Operation",type=string,JSONPath=`.status.operation`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Stale",type=string,JSONPath=`.status.conditions[?(@.type=="Stale")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Operation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   OperationSpec   `json:"spec"`
	Status OperationStatus `json:"status,omitempty"`
}

// OperationList is a list of Operations.
//
// +kubebuilder:object:root=true
type OperationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Operation `json:"items"`
}
