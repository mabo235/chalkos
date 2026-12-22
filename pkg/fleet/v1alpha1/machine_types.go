package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Architecture is the architecture of a machine and its images.
// +kubebuilder:validation:Enum=x86-64;arm64
type Architecture string

// MachineSettings are the settings of a single machine, inline in a pool or in a Machine.
type MachineSettings struct {
	// Address is where the node's chalkd can be reached: a host or host:port. Empty until known.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Address string `json:"address,omitempty"`
	// Configs are the machine's own MachineConfigs. It gets them after its cluster's and its
	// pool's.
	// +optional
	Configs []ConfigRef `json:"configs,omitempty"`
	// Files are the machine's own config files, which it gets after Configs. They are paths and
	// globs relative to the file that declares the machine. Only chalkctl reads them, and the API
	// server refuses them. chalkctl cluster import turns each file into a MachineConfig.
	// +kubebuilder:validation:XValidation:rule="false",message="files is resolved by chalkctl; use chalkctl cluster import"
	// +optional
	Files []string `json:"files,omitempty"`
	// Facts are values about the machine, such as its root disk or rack. Its pool's nodeTemplate
	// reads them as machine.spec.facts.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Facts *apiextensionsv1.JSON `json:"facts,omitempty"`
	// Locked excludes the node from runs over all of its cluster's nodes. A run that names the node
	// still includes it.
	// +optional
	Locked bool `json:"locked,omitempty"`
	// Architecture is the machine's architecture: x86-64 or arm64. When omitted, the pool's
	// applies. When the image's reference names an index of several architectures, it selects the
	// image the machine gets.
	// +optional
	Architecture Architecture `json:"architecture,omitempty"`
	// Fingerprint is the fingerprint of the certificate the node presents in maintenance mode,
	// which its console shows. It can be written with or without "sha256:" and colons. If set, the
	// controller installs the node only if its certificate has this fingerprint. Otherwise the
	// controller trusts the first certificate the node presents and records its fingerprint in
	// status.os.fingerprint. chalkctl does not read this field.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Fingerprint string `json:"fingerprint,omitempty"`
}

// MachineSpec is a Machine's spec.
type MachineSpec struct {
	// ClusterRef names the cluster the machine belongs to. It must match the clusterRef of its
	// pool. It makes it possible to find a cluster's objects without reading the pools.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterRef is immutable"
	ClusterRef LocalRef `json:"clusterRef"`
	// PoolRef names the pool the machine belongs to. The pool determines its cluster, image and
	// shared config.
	PoolRef         LocalRef `json:"poolRef"`
	MachineSettings `json:",inline"`
}

// MachinePhase is the phase of a Machine's life.
// +kubebuilder:validation:Enum=Pending;Maintenance;Installing;Running;Updating;Removing;Unreachable;Failed
type MachinePhase string

// The phases of a Machine.
const (
	MachinePending     MachinePhase = "Pending"
	MachineMaintenance MachinePhase = "Maintenance"
	MachineInstalling  MachinePhase = "Installing"
	MachineRunning     MachinePhase = "Running"
	MachineUpdating    MachinePhase = "Updating"
	MachineRemoving    MachinePhase = "Removing"
	// MachineUnreachable means that the controller could not reach the node when it last tried, or
	// that a different node answered. The rest of the status is what the controller last read.
	MachineUnreachable MachinePhase = "Unreachable"
	MachineFailed      MachinePhase = "Failed"
)

// MachineOS is what the node's chalkd reports about its system.
type MachineOS struct {
	// Fingerprint is the fingerprint of the node's chalkd certificate.
	// +optional
	Fingerprint string `json:"fingerprint,omitempty"`
	// RootHash is the root hash of the image the node runs.
	// +optional
	RootHash string `json:"rootHash,omitempty"`
	// StagedRootHash is the root hash of the image staged for the node's next boot.
	// +optional
	StagedRootHash string `json:"stagedRootHash,omitempty"`
	// DesiredRootHash is the root hash of the image the machine's pool names. The controller
	// upgrades the node to it.
	// +optional
	DesiredRootHash string `json:"desiredRootHash,omitempty"`
	// CertificateNotAfter is when the node's chalkd certificate expires.
	// +optional
	CertificateNotAfter *metav1.Time `json:"certificateNotAfter,omitempty"`
	// CertificateRenewAt is when the node's chalkd certificate becomes due for renewal, after two
	// thirds of its lifetime.
	// +optional
	CertificateRenewAt *metav1.Time `json:"certificateRenewAt,omitempty"`
	// TrustGeneration is the generation of the trust the node holds.
	// +optional
	TrustGeneration int64 `json:"trustGeneration,omitempty"`
}

// MachineConfigVersions are the versions of the node's config. A version is a hash of the
// documents, with every Secret value replaced by its own hash.
type MachineConfigVersions struct {
	// Running is the version the node runs.
	// +optional
	Running string `json:"running,omitempty"`
	// Staged is the version staged for the node's next boot.
	// +optional
	Staged string `json:"staged,omitempty"`
	// Desired is the version of the documents the controller would deliver.
	// +optional
	Desired string `json:"desired,omitempty"`
}

// MachineStatus is a Machine's status: what the controller knows about the node.
type MachineStatus struct {
	// ObservedGeneration is the generation of the spec the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Phase is the phase of the machine's life.
	// +optional
	Phase MachinePhase `json:"phase,omitempty"`
	// OS is what the node reports about its system.
	// +optional
	OS *MachineOS `json:"os,omitempty"`
	// Config holds the versions of the node's config.
	// +optional
	Config *MachineConfigVersions `json:"config,omitempty"`
	// Update is the node's state in its cluster's last run.
	// +optional
	Update *MachineUpdate `json:"update,omitempty"`
	// Conditions are the machine's conditions, such as Ready, UpToDate, AddressKnown and
	// Installed.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Machine is a node of a MachinePool. Its name is the node's name, which is written into the node's
// certificate at install. A Machine can therefore not be renamed, and its name must not be reused.
// A Machine is either written by hand or created by the controller from an entry in its pool's
// machines. In the second case the pool owns it, and the controller keeps it in line with the
// entry.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=cmach,categories=chalkos
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.clusterRef.name`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.poolRef.name`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.spec.address`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Up-to-date",type=string,JSONPath=`.status.conditions[?(@.type=="UpToDate")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Machine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   MachineSpec   `json:"spec"`
	Status MachineStatus `json:"status,omitempty"`
}

// MachineList is a list of Machines.
//
// +kubebuilder:object:root=true
type MachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Machine `json:"items"`
}
