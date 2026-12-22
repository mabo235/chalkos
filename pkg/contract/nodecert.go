package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// NodeCertificateFile says how the image's nodes renew their node certificates.
const NodeCertificateFile = "node-certificate.json"

// NodeCertificate says how an image's nodes renew their node certificates if they do not have a
// node issuer themselves.
type NodeCertificate struct {
	// RenewVia is the node through which to renew, or nil.
	RenewVia *RenewVia `json:"renewVia,omitempty"`
}

// RenewVia is an Endpoint. A node renews its certificate through the chalkd behind it.
type RenewVia struct {
	// EndpointExpr is a CEL expression for the Endpoint's name. It can use the node and the config
	// it runs.
	EndpointExpr string `json:"endpoint"`
	// Port is the name of the Endpoint's port for chalkd. If the Endpoint has no such port,
	// chalkd's default port is used.
	Port string `json:"port"`

	rule *rules.StringRule
}

// Endpoint returns the name of the Endpoint through which the node renews. docs is the config it
// runs.
func (r *RenewVia) Endpoint(docs config.Redacted, node string) (string, error) {
	return r.rule.String(docs, node)
}

// readNodeCertificate reads file and compiles its expression. It refuses unknown fields. If the
// file is missing, it returns the zero NodeCertificate.
func readNodeCertificate(file string) (NodeCertificate, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return NodeCertificate{}, nil
	}
	if err != nil {
		return NodeCertificate{}, err
	}
	var n NodeCertificate
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil {
		return NodeCertificate{}, fmt.Errorf("%s: %w", file, err)
	}
	if n.RenewVia != nil {
		if n.RenewVia.rule, err = rules.CompileString("chalkos.nodeCertificate.renewVia.endpoint", n.RenewVia.EndpointExpr); err != nil {
			return NodeCertificate{}, fmt.Errorf("%s: %w", file, err)
		}
	}
	return n, nil
}
