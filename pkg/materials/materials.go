// Package materials reads an image's declarations of its flavor's managed secrets,
// /etc/chalkos/secrets.json. They declare:
//
//   - the materials that chalkctl generates per cluster and keeps in the secrets file;
//   - the leaves that it issues from them for each node;
//   - what each role of the cluster receives;
//   - the units that read them as credentials.
//
// chalkd, chalkctl and the SDK use this package.
package materials

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// APIVersion is the version of secrets.json this package reads.
const APIVersion = "secrets.chalkos.dev/v1alpha1"

// File is the name of the declarations' file in an image's /etc/chalkos, in its image directory and
// in the contract of its OCI artifact.
const File = "secrets.json"

// Type is a material's type. A new type needs a chalkos release.
type Type string

const (
	X509CA            Type = "x509-ca"
	SigningKey        Type = "signing-key"
	NamedSymmetricKey Type = "named-symmetric-key"
	Random            Type = "random"
	// Leaf is a certificate that is issued per node from an x509-ca material. It is never stored in
	// the secrets file.
	Leaf Type = "leaf"
)

// article returns the type with its indefinite article, for messages.
func (t Type) article() string {
	if t == X509CA {
		return "an " + string(t)
	}
	return "a " + string(t)
}

// Types has the types that a material may have, in the order in which messages list them.
var Types = []Type{X509CA, SigningKey, NamedSymmetricKey, Random}

// NodeIssuer is the only core material that a flavor may share, and only with its key.
const NodeIssuer = "nodeIssuer"

// Node is the pseudo-material for the node's own certificate and key. A unit that is granted it can
// talk to other nodes of the cluster as the node. No material may have this name.
const Node = "node"

// Declarations is the content of an image's secrets.json.
type Declarations struct {
	APIVersion string              `json:"apiVersion"`
	Flavor     string              `json:"flavor"`
	Materials  map[string]Material `json:"materials,omitempty"`
	Leaves     map[string]LeafSpec `json:"leaves,omitempty"`
	Shares     []Share             `json:"shares,omitempty"`
	GrantTo    map[string][]string `json:"grantTo,omitempty"`
}

// Material is a managed material with the parameters from which it is generated.
type Material struct {
	Type Type `json:"type"`
	// An x509-ca is generated from Subject, Algorithm and Lifetime, and a signing-key from
	// Algorithm.
	Subject   *Subject `json:"subject,omitempty"`
	Algorithm string   `json:"algorithm,omitempty"`
	Lifetime  string   `json:"lifetime,omitempty"`
	// CrossSign makes a rotation of an x509-ca record the new CA signed by the old one, from the
	// rotation's begin to its finish. Nodes with the CA serve this cross certificate after their
	// chain. A client that only trusts the old CA can then verify a certificate from the new one.
	// The CAs are made with a path length of one, to allow the cross certificate below them.
	CrossSign bool `json:"crossSign,omitempty"`
	// A random value is generated from Bytes, and a named-symmetric-key from Bytes and
	// NameTemplate.
	Bytes        int    `json:"bytes,omitempty"`
	NameTemplate string `json:"nameTemplate,omitempty"`
	// Group is the name of a group of materials that are rotated together, such as a flavor's CAs.
	Group string `json:"group,omitempty"`
}

// Subject is a certificate's subject. In a leaf, CommonName is a CEL expression.
type Subject struct {
	CommonName    string   `json:"commonName"`
	Organizations []string `json:"organizations,omitempty"`
}

// LeafSpec describes a certificate that is issued from an x509-ca material for each node that
// receives it. Subject.CommonName, DNSNames and IPAddresses are CEL expressions over node and role.
type LeafSpec struct {
	From        string   `json:"from"`
	Subject     Subject  `json:"subject"`
	DNSNames    string   `json:"dnsNames,omitempty"`
	IPAddresses string   `json:"ipAddresses,omitempty"`
	Usages      []string `json:"usages"`
	Lifetime    string   `json:"lifetime"`
	RenewBefore string   `json:"renewBefore,omitempty"`
}

// RenewAt returns when a leaf that is valid from notBefore to notAfter must be issued again. This
// is RenewBefore before notAfter. Without RenewBefore, it is after two thirds of the lifetime, like
// in pki.RenewAt.
func (l LeafSpec) RenewAt(notBefore, notAfter time.Time) time.Time {
	if before, err := ParseLifetime(l.RenewBefore); err == nil {
		return notAfter.Add(-before)
	}
	return pki.RenewAt(&x509.Certificate{NotBefore: notBefore, NotAfter: notAfter})
}

// Share says what the nodes selected by To receive. Key lists materials that are shared with their
// keys and accepted values. Trust lists materials of which only the certificates or public keys are
// shared. Leaves lists the leaves that are issued for each node.
type Share struct {
	To     string   `json:"to"`
	Key    []string `json:"key,omitempty"`
	Trust  []string `json:"trust,omitempty"`
	Leaves []string `json:"leaves,omitempty"`
}

// SharesKey reports whether any share gives nodes the material name with its key.
func (d *Declarations) SharesKey(name string) bool {
	for _, s := range d.Shares {
		if slices.Contains(s.Key, name) {
			return true
		}
	}
	return false
}

// UnitsGranted returns the units in grantTo that are granted one of names or a leaf issued from
// one, in name order.
func (d *Declarations) UnitsGranted(names []string) []string {
	var units []string
	for _, unit := range slices.Sorted(maps.Keys(d.GrantTo)) {
		if slices.ContainsFunc(d.GrantTo[unit], func(g string) bool {
			leaf, isLeaf := d.Leaves[g]
			return slices.Contains(names, g) || isLeaf && slices.Contains(names, leaf.From)
		}) {
			units = append(units, unit)
		}
	}
	return units
}

// Decode reads secrets.json and validates it. It checks the version first, so that a file of
// another version gives a clear error, and refuses unknown fields.
func Decode(data []byte) (*Declarations, error) {
	var version struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		return nil, fmt.Errorf("parse %s: %w", File, err)
	}
	if version.APIVersion != APIVersion {
		return nil, fmt.Errorf("%s is %s; this chalkos reads %s", File, version.APIVersion, APIVersion)
	}
	var d Declarations
	if err := jsonfile.DecodeStrict(data, &d); err != nil {
		return nil, fmt.Errorf("parse %s: %w", File, err)
	}
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	return &d, nil
}

// Digest identifies the parameters from which a material is generated. If it changes, a rotation
// adopts the new parameters. Group is not included, because it does not affect the value.
func (m Material) Digest() string {
	m.Group = ""
	data, _ := json.Marshal(m)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Describe returns a short description of the material, such as "random, 32 bytes" or "x509-ca, CN
// acmedb replication".
func (m Material) Describe() string {
	switch m.Type {
	case X509CA:
		if m.Subject != nil {
			return fmt.Sprintf("%s, CN %s", m.Type, m.Subject.CommonName)
		}
	case SigningKey:
		return fmt.Sprintf("%s, %s", m.Type, m.Algorithm)
	case NamedSymmetricKey, Random:
		return fmt.Sprintf("%s, %d bytes", m.Type, m.Bytes)
	}
	return string(m.Type)
}

var (
	lifetimePattern = regexp.MustCompile(`^([0-9]+)([ydhm])$`)
	namePattern     = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)
	templatePattern = regexp.MustCompile(`^[a-z0-9-]*$`)
)

// ParseLifetime parses a lifetime: a positive number followed by y (365 days), d, h or m.
func ParseLifetime(s string) (time.Duration, error) {
	m := lifetimePattern.FindStringSubmatch(s)
	if m == nil || strings.Trim(m[1], "0") == "" {
		return 0, fmt.Errorf("lifetime %q: want a number and y, d, h or m, such as 90d", s)
	}
	unit := map[string]time.Duration{"y": 365 * 24 * time.Hour, "d": 24 * time.Hour, "h": time.Hour, "m": time.Minute}[m[2]]
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > int64(math.MaxInt64/unit) {
		return 0, fmt.Errorf("lifetime %q is too long; the longest is %dy", s, math.MaxInt64/(365*24*time.Hour))
	}
	return time.Duration(n) * unit, nil
}

// Validate checks the names, types and generation parameters of the materials. It also checks that
// leaves are issued from x509-ca materials, and that shares and grants only refer to what is
// declared.
func (d Declarations) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(d.Materials)) {
		if err := validName("material", name); err != nil {
			return err
		}
		if err := d.Materials[name].validate(); err != nil {
			return fmt.Errorf("material %s: %w", name, err)
		}
		// A group is rotated by its name, so no material or leaf may have the same name.
		if g := d.Materials[name].Group; g != "" {
			if err := validName("group", g); err != nil {
				return fmt.Errorf("material %s: %w", name, err)
			}
			if d.declared(g) {
				return fmt.Errorf("material %s: the group %s has the name of a material or leaf", name, g)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Leaves)) {
		if err := validName("leaf", name); err != nil {
			return err
		}
		if _, ok := d.Materials[name]; ok {
			return fmt.Errorf("leaf %s: a material has the name already", name)
		}
		if err := d.validateLeaf(d.Leaves[name]); err != nil {
			return fmt.Errorf("leaf %s: %w", name, err)
		}
	}
	for i, s := range d.Shares {
		if err := d.validateShare(s); err != nil {
			return fmt.Errorf("shares[%d]: %w", i, err)
		}
	}
	for _, unit := range slices.Sorted(maps.Keys(d.GrantTo)) {
		if !strings.HasSuffix(unit, ".service") {
			return fmt.Errorf("grantTo %s: a unit name ends in .service", unit)
		}
		for _, name := range d.GrantTo[unit] {
			if name != Node && !d.declared(name) {
				return fmt.Errorf("grantTo %s: %s is declared neither as a material nor as a leaf", unit, name)
			}
		}
	}
	return nil
}

func validName(what, name string) error {
	if name == NodeIssuer || name == Node {
		return fmt.Errorf("%s %s: the name is core material's", what, name)
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("%s %q: a name starts with a lower-case letter and holds letters and digits", what, name)
	}
	return nil
}

func (d Declarations) declared(name string) bool {
	_, material := d.Materials[name]
	_, leaf := d.Leaves[name]
	return material || leaf
}

// validate checks a material's type and that only the fields of that type are set.
func (m Material) validate() error {
	if !slices.Contains(Types, m.Type) {
		return fmt.Errorf("type %q is none of %s", m.Type, strings.Join([]string{string(X509CA), string(SigningKey), string(NamedSymmetricKey), string(Random)}, ", "))
	}
	set := map[string]bool{
		"subject":      m.Subject != nil,
		"algorithm":    m.Algorithm != "",
		"lifetime":     m.Lifetime != "",
		"crossSign":    m.CrossSign,
		"bytes":        m.Bytes != 0,
		"nameTemplate": m.NameTemplate != "",
	}
	applies := map[Type][]string{
		X509CA:            {"subject", "algorithm", "lifetime", "crossSign"},
		SigningKey:        {"algorithm"},
		NamedSymmetricKey: {"bytes", "nameTemplate"},
		Random:            {"bytes"},
	}[m.Type]
	for _, field := range []string{"subject", "algorithm", "lifetime", "crossSign", "bytes", "nameTemplate"} {
		if set[field] && !slices.Contains(applies, field) {
			return fmt.Errorf("%s does not apply to %s", field, m.Type.article())
		}
	}
	switch m.Type {
	case X509CA:
		if m.Subject == nil || m.Subject.CommonName == "" {
			return fmt.Errorf("an x509-ca names subject.commonName")
		}
		if m.Algorithm != "ecdsa-p256" {
			return fmt.Errorf("algorithm %q of an x509-ca is not ecdsa-p256", m.Algorithm)
		}
		if _, err := ParseLifetime(m.Lifetime); err != nil {
			return err
		}
	case SigningKey:
		if !slices.Contains([]string{"ecdsa-p256", "ed25519", "rsa-3072"}, m.Algorithm) {
			return fmt.Errorf("algorithm %q is none of ecdsa-p256, ed25519, rsa-3072", m.Algorithm)
		}
	case NamedSymmetricKey, Random:
		if m.Bytes < 16 || m.Bytes > 64 {
			return fmt.Errorf("bytes %d is not from 16 to 64", m.Bytes)
		}
		if m.Type == NamedSymmetricKey {
			if strings.Count(m.NameTemplate, "{time}") != 1 || !templatePattern.MatchString(strings.Replace(m.NameTemplate, "{time}", "", 1)) {
				return fmt.Errorf("nameTemplate %q holds {time} and otherwise lower-case letters, digits and dashes", m.NameTemplate)
			}
		}
	}
	return nil
}

func (d Declarations) validateLeaf(l LeafSpec) error {
	if from, ok := d.Materials[l.From]; !ok || from.Type != X509CA {
		return fmt.Errorf("from names %s, which is no x509-ca material", l.From)
	}
	if l.Subject.CommonName == "" {
		return fmt.Errorf("subject.commonName is empty")
	}
	if len(l.Usages) == 0 {
		return fmt.Errorf("usages name server, client or both")
	}
	for _, u := range l.Usages {
		if u != "server" && u != "client" {
			return fmt.Errorf("usage %q is neither server nor client", u)
		}
	}
	lifetime, err := ParseLifetime(l.Lifetime)
	if err != nil {
		return err
	}
	if l.RenewBefore != "" {
		before, err := ParseLifetime(l.RenewBefore)
		if err != nil {
			return fmt.Errorf("renewBefore: %w", err)
		}
		if before >= lifetime {
			return fmt.Errorf("renewBefore %s is not below lifetime %s", l.RenewBefore, l.Lifetime)
		}
	}
	return nil
}

func (d Declarations) validateShare(s Share) error {
	if s.To == "" {
		return fmt.Errorf("to names no nodes")
	}
	for _, list := range []struct {
		names []string
		key   bool
		leaf  bool
	}{{s.Key, true, false}, {s.Trust, false, false}, {s.Leaves, false, true}} {
		for _, name := range list.names {
			if name == NodeIssuer {
				if !list.key {
					return fmt.Errorf("nodeIssuer is core material a flavor shares only with key")
				}
				continue
			}
			_, isLeaf := d.Leaves[name]
			if !d.declared(name) {
				return fmt.Errorf("%s is declared neither as a material nor as a leaf", name)
			}
			if isLeaf && !list.leaf {
				return fmt.Errorf("%s is a leaf, which goes in leaves", name)
			}
			if !isLeaf && list.leaf {
				return fmt.Errorf("%s is a material, which goes in key or trust", name)
			}
		}
	}
	for _, name := range s.Trust {
		if t := d.Materials[name].Type; t == NamedSymmetricKey || t == Random {
			return fmt.Errorf("%s has nothing to trust; share %s with key", t.article(), name)
		}
	}
	return nil
}
