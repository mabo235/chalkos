package hook

import (
	"context"
	"reflect"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
)

// DeliveryAPIVersion is the version of a delivery check's arguments.
const DeliveryAPIVersion = "delivery.chalkos.dev/v1"

// MaxDeliveryTimeout is the longest timeout of a delivery check. chalkd has the node's change lock
// while the check runs.
const MaxDeliveryTimeout = 2 * time.Minute

// The phases of a delivery, for Delivery.Phase.
const (
	// PhaseApply is a delivery to the running image: ApplyConfig or its dry run.
	PhaseApply = "apply"
	// PhaseStaged is config for an image that is not running yet. This is the image staged in the
	// inactive slot, or the one that an upgrade writes.
	PhaseStaged = "staged"
	// PhaseInstall is the config, materials and trust that an install writes.
	PhaseInstall = "install"
)

// Delivery is the information that a delivery check gets before the node changes. Documents are
// redacted in the same way as for the image's rules: the values of a Secret and the data of an
// embedded Secret are replaced by their SHA-256. Materials only have their public parts.
type Delivery struct {
	// APIVersion is DeliveryAPIVersion.
	APIVersion string `json:"apiVersion"`
	// Phase is PhaseApply, PhaseStaged or PhaseInstall.
	Phase string `json:"phase"`
	// DryRun is set for a dry run of a delivery to the running image. It changes nothing.
	DryRun bool `json:"dryRun"`
	// Config is the config that the node will run after the delivery. It is nil if the delivery
	// keeps the node's config, for example because it only has materials.
	Config *DeliveryConfig `json:"config"`
	// Running is the config that the node runs now. It is nil if there is none, as during an
	// install.
	Running *DeliveryConfig `json:"running"`
	// Materials are the materials in the delivery, or nil.
	Materials *DeliveryMaterials `json:"materials"`
	// Trust is what the node will trust after the delivery.
	Trust DeliveryTrust `json:"trust"`
	// NodeCertificate is set when the delivery replaces the node's certificate.
	NodeCertificate bool `json:"nodeCertificate"`
}

// DeliveryConfig is a config with its version and its redacted documents. The documents include
// their defaults.
type DeliveryConfig struct {
	Version   string           `json:"version"`
	Documents []map[string]any `json:"documents"`
}

// Document returns the document with the kind and name from Documents, and false if there is none.
func (c *DeliveryConfig) Document(apiVersion, kind, name string) (map[string]any, bool) {
	if c == nil {
		return nil, false
	}
	for _, d := range c.Documents {
		if d["apiVersion"] == apiVersion && d["kind"] == kind {
			if md, _ := d["metadata"].(map[string]any); md["name"] == name {
				return d, true
			}
		}
	}
	return nil, false
}

// DeliveryMaterials are the materials in a delivery, by name, and the cluster they belong to.
type DeliveryMaterials struct {
	Cluster string                      `json:"cluster"`
	Items   map[string]DeliveryMaterial `json:"items"`
}

// DeliveryMaterial is one material without its secret parts.
type DeliveryMaterial struct {
	// Type is x509-ca, signing-key, named-symmetric-key, random or leaf.
	Type string `json:"type"`
	// Digest is the material's digest, the same as in the node's status.
	Digest string `json:"digest"`
	// Certificate is the PEM certificate of an x509-ca or a leaf. It is empty for the other types.
	Certificate string `json:"certificate,omitempty"`
	// WithKey is set if the node gets the material with its key.
	WithKey bool `json:"withKey"`
}

// DeliveryTrust is what a node trusts.
type DeliveryTrust struct {
	// Cluster is the node's cluster. It is empty for a node that trusts no node issuer.
	Cluster string `json:"cluster"`
	// Replaced is set if the delivery replaces the cluster CAs and node issuers that the node
	// trusts.
	Replaced bool `json:"replaced"`
	// ClusterCA has the cluster CAs in PEM. The issuing one is first.
	ClusterCA string `json:"clusterCA"`
}

// DeliveryFacts are the facts of a delivery check. Its warnings are part of the response to the
// client.
type DeliveryFacts struct {
	Warnings []string `json:"warnings,omitempty"`
}

// DeliveryCheck returns the hook for an image's delivery check (chalkos.nodeHooks.deliveryCheck).
// This is a read hook that chalkd calls before a delivery changes the node. OK allows the delivery,
// and Denied refuses it. Retry refuses it as busy, and the caller tries again after the delay. The
// timeout is at most MaxDeliveryTimeout.
func DeliveryCheck(name string, fn func(ctx context.Context, c Call, d Delivery) Result[DeliveryFacts], opts ...Option) Handler {
	return Read(name, fn, opts...)
}

// DeliverySchema returns the argument schema of every delivery check. An image's build compares a
// hook's schema with it.
func DeliverySchema() *structpb.Struct {
	s, _, err := schemaOf(reflect.TypeFor[Delivery](), "/args")
	if err != nil {
		panic(err)
	}
	return mustStruct(s)
}
