package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ClusterTrust is a cluster's trust, as recorded in its secrets store.
type ClusterTrust struct {
	// Generation is the trust generation. Every change of the lists or the cluster's CAs raises it.
	Generation int64 `json:"generation"`
	// CAFingerprints are the fingerprints of the cluster CAs that nodes trust. The one that issues
	// comes first.
	// +optional
	CAFingerprints []string `json:"caFingerprints,omitempty"`
	// RevocationsVersion is the version of the revocation list.
	// +optional
	RevocationsVersion int64 `json:"revocationsVersion,omitempty"`
	// Revoked are the names with a cutoff.
	// +optional
	Revoked []RevokedName `json:"revoked,omitempty"`
	// Retired are the names that were retired for good.
	// +optional
	Retired []string `json:"retired,omitempty"`
	// Pending are the revocations the cluster's flavor has not taken yet.
	// +optional
	Pending []PendingRevocation `json:"pending,omitempty"`
	// Rotation is the rotation recorded in the store, if one is running.
	// +optional
	Rotation *RecordedRotation `json:"rotation,omitempty"`
	// Expiries say when the CAs that currently issue expire, and when their rotation becomes due.
	// +optional
	Expiries []CAExpiry `json:"expiries,omitempty"`
}

// RevokedName is a name with a cutoff. Its certificates issued before IssuedBefore are refused.
type RevokedName struct {
	Name         string      `json:"name"`
	IssuedBefore metav1.Time `json:"issuedBefore"`
	// +optional
	Reason string `json:"reason,omitempty"`
}

// PendingRevocation is a revocation the cluster's flavor has not taken yet.
type PendingRevocation struct {
	Name string `json:"name"`
	// +optional
	Retired  bool        `json:"retired,omitempty"`
	Recorded metav1.Time `json:"recorded"`
}

// RecordedRotation is a rotation recorded in the secrets store.
type RecordedRotation struct {
	// Target is <cluster>/<name>, as in chalkctl rotate.
	Target string `json:"target"`
	Phase  string `json:"phase"`
	// +optional
	Applied bool        `json:"applied,omitempty"`
	Begun   metav1.Time `json:"begun"`
}

// CAExpiry is when a CA that currently issues expires.
type CAExpiry struct {
	// Target is the rotation target that replaces the CA, such as prod/ca.
	Target   string      `json:"target"`
	NotAfter metav1.Time `json:"notAfter"`
	// RenewAt is when its rotation becomes due, after two thirds of its lifetime.
	RenewAt metav1.Time `json:"renewAt"`
}
