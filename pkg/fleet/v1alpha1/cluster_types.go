package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterSpec is a Cluster's spec.
type ClusterSpec struct {
	// Flavor is the flavor every image of the cluster carries. Leave it out for images without one.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	Flavor string `json:"flavor,omitempty"`
	// Images are the images the cluster's nodes run, by name. A pool selects one with imageName.
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$'))",message="image names are lower-case letters, digits, '-' and '.'"
	// +optional
	Images map[string]Image `json:"images,omitempty"`
	// Configs are the MachineConfigs that every node of the cluster gets, before its pool's and its
	// own.
	// +optional
	Configs []ConfigRef `json:"configs,omitempty"`
	// Files are config files that every node of the cluster gets after Configs. They are paths and
	// globs relative to the file that declares the Cluster. Only chalkctl reads them, and the API
	// server refuses them. chalkctl cluster import turns each file into a MachineConfig.
	// +kubebuilder:validation:XValidation:rule="false",message="files is resolved by chalkctl; use chalkctl cluster import"
	// +optional
	Files []string `json:"files,omitempty"`
	// Secrets is where the cluster's secrets are. Without it, the controller creates a Secret named
	// <cluster>-secrets and keeps them there.
	// +optional
	Secrets *SecretsSource `json:"secrets,omitempty"`
	// BootstrapClients are the certificates an install can present to a machine whose image carries
	// a Bootstrap CA. It presents the first one that CA issued, or else the cluster's admin
	// certificate. The controller reads the Secrets; chalkctl reads the files of the same
	// documents.
	// +optional
	BootstrapClients []BootstrapClient `json:"bootstrapClients,omitempty"`
	// Rollout holds the defaults for the cluster's runs. A pool can narrow them.
	// +optional
	Rollout *Rollout `json:"rollout,omitempty"`
	// RotationPolicy says whether the controller rotates the cluster's CAs and materials when they
	// enter their renewal window.
	// +optional
	RotationPolicy *RotationPolicy `json:"rotationPolicy,omitempty"`
	// Paused stops the controller from acting on the cluster.
	// +kubebuilder:default=false
	// +optional
	Paused bool `json:"paused,omitempty"`
}

// Image is an image in the cluster's catalogue.
type Image struct {
	// Source is where the image comes from.
	Source ImageSource `json:"source"`
}

// ImageSource is where an image comes from. The controller only reads images from OCI registries.
// chalkctl also accepts the directory of an image build.
// +kubebuilder:validation:XValidation:rule="has(self.oci) || has(self.directory)",message="oci names the image's reference in a registry"
type ImageSource struct {
	// Directory is an image build's directory, relative to the file that declares the Cluster. Only
	// chalkctl reads it, and the API server refuses it.
	// +kubebuilder:validation:XValidation:rule="false",message="directory is read by chalkctl; push the image with chalkbuild push and name its oci reference"
	// +optional
	Directory string `json:"directory,omitempty"`
	// OCI is the image's reference in an OCI registry, with a tag or a digest, such as
	// ghcr.io/example/node-metal:v1.
	// +kubebuilder:validation:MinLength=1
	// +optional
	OCI string `json:"oci,omitempty"`
}

// SecretsSource is where the cluster's secrets are: a Kubernetes Secret in the namespace. chalkctl
// also accepts a secrets file.
type SecretsSource struct {
	// File is a secrets file, relative to the file that declares the Cluster. Only chalkctl reads
	// it, and the API server refuses it.
	// +kubebuilder:validation:XValidation:rule="false",message="file is read by chalkctl; use chalkctl cluster import, which moves the secrets file into a Secret"
	// +optional
	File *SecretsFile `json:"file,omitempty"`
	// SecretRef names a Kubernetes Secret that holds the secrets.
	// +optional
	SecretRef *LocalRef `json:"secretRef,omitempty"`
}

// SecretsFile is a secrets file for chalkctl.
type SecretsFile struct {
	// Path of the file, relative to the file that declares the Cluster.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// BootstrapClient is a client certificate of a Bootstrap CA, with its key. It is used to install
// the cluster's machines in maintenance mode when their image carries that CA. Exactly one field is
// set: a kubernetes.io/tls Secret, which the controller reads, or a file, which chalkctl reads.
// +kubebuilder:validation:XValidation:rule="has(self.file) != has(self.secretRef)",message="a bootstrap client names exactly one of file and secretRef"
type BootstrapClient struct {
	// File is a PEM file with the certificate and its key, as chalkbuild bootstrap-ca client writes
	// it. Its path is relative to the file that declares the Cluster. Only chalkctl reads it, and
	// the API server refuses it.
	// +kubebuilder:validation:XValidation:rule="false",message="file is read by chalkctl; use chalkctl cluster import, which moves it into a kubernetes.io/tls Secret"
	// +optional
	File *BootstrapClientFile `json:"file,omitempty"`
	// SecretRef names a kubernetes.io/tls Secret in the namespace with the certificate and its key.
	// +optional
	SecretRef *LocalRef `json:"secretRef,omitempty"`
}

// BootstrapClientFile is a bootstrap client's file.
type BootstrapClientFile struct {
	// Path of the file, relative to the file that declares the Cluster.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// ClusterMember is a member of a cluster, from any of its pools.
type ClusterMember struct {
	// Name is the Machine's name.
	Name string `json:"name"`
	// Pool is the pool the Machine belongs to.
	// +optional
	Pool string `json:"pool,omitempty"`
	// Provision is the Provision that created the member's Machine, if there is one.
	// +optional
	Provision string `json:"provision,omitempty"`
	// Address is where the node's chalkd can be reached.
	// +optional
	Address string `json:"address,omitempty"`
	// Role is the node's role in the cluster's flavor, such as coordinator.
	// +optional
	Role string `json:"role,omitempty"`
	// State is the member's state, such as Ready or Joining.
	// +optional
	State string `json:"state,omitempty"`
}

// ClusterStatus is a Cluster's status.
type ClusterStatus struct {
	// ObservedGeneration is the generation of the spec the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Members are the machines from all pools of the cluster.
	// +listType=map
	// +listMapKey=name
	// +optional
	Members []ClusterMember `json:"members,omitempty"`
	// Images are the cluster's images by their name in spec.images. Each is pinned to the digest
	// its reference had when the controller resolved it.
	// +optional
	Images map[string]ResolvedImage `json:"images,omitempty"`
	// Trust is the cluster's trust, as recorded in its secrets store. It contains nothing secret.
	// +optional
	Trust *ClusterTrust `json:"trust,omitempty"`
	// Run is the record of the cluster's last run.
	// +optional
	Run *ClusterRun `json:"run,omitempty"`
	// Conditions are the cluster's conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Cluster is a chalkos cluster. It defines the flavor its images carry, the images, the config its
// nodes get, where its secrets are, and its defaults for runs. Its nodes are the Machines of the
// MachinePools that name it. A namespace can hold any number of Clusters, and each is managed
// separately.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories=chalkos
// +kubebuilder:printcolumn:name="Flavor",type=string,JSONPath=`.spec.flavor`
// +kubebuilder:printcolumn:name="Trust",type=integer,JSONPath=`.status.trust.generation`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.paused`
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.status.run.state`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Cluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterSpec   `json:"spec,omitempty"`
	Status ClusterStatus `json:"status,omitempty"`
}

// ClusterList is a list of Clusters.
//
// +kubebuilder:object:root=true
type ClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Cluster `json:"items"`
}
