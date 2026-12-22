package v1alpha1

import (
	"encoding/json"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// ConfigDocument is a config document in a MachineConfig or in a pool's nodeTemplate. The CRD
// requires apiVersion, kind and metadata, and keeps every other field as written. The API server
// does not check the metadata or the other fields, because chalkctl reads the document.
//
// +kubebuilder:pruning:PreserveUnknownFields
type ConfigDocument struct {
	// APIVersion is the document's API version.
	// +kubebuilder:validation:MinLength=1
	APIVersion string `json:"apiVersion"`
	// Kind is the document's kind.
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`
	// Metadata is the document's metadata, as written.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	Metadata apiextensionsv1.JSON `json:"metadata"`
	// Fields are the document's other top-level fields, such as spec. They are encoded beside
	// apiVersion, kind and metadata.
	Fields map[string]apiextensionsv1.JSON `json:"-"`
}

// MarshalJSON encodes the document as one object.
func (d ConfigDocument) MarshalJSON() ([]byte, error) {
	m := make(map[string]any, len(d.Fields)+3)
	for k, v := range d.Fields {
		m[k] = v
	}
	m["apiVersion"] = d.APIVersion
	m["kind"] = d.Kind
	if d.Metadata.Raw != nil {
		m["metadata"] = d.Metadata
	}
	return json.Marshal(m)
}

// UnmarshalJSON decodes a document, keeping its other fields in Fields.
func (d *ConfigDocument) UnmarshalJSON(b []byte) error {
	var m map[string]apiextensionsv1.JSON
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*d = ConfigDocument{}
	for k, p := range map[string]*string{"apiVersion": &d.APIVersion, "kind": &d.Kind} {
		if v, ok := m[k]; ok {
			if err := json.Unmarshal(v.Raw, p); err != nil {
				return err
			}
			delete(m, k)
		}
	}
	if v, ok := m["metadata"]; ok {
		d.Metadata = v
		delete(m, "metadata")
	}
	if len(m) > 0 {
		d.Fields = m
	}
	return nil
}
