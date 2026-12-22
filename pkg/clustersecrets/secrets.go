// Package clustersecrets reads and writes a cluster's secrets file. The file has the cluster CA and
// node issuer, the recovery secret, the signed lists and trust generation, the age recipients, the
// materials that the cluster's images declare, and the state of a rotation. The package also locks
// the file and replaces it, keeping the previous version.
package clustersecrets

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Version is the only version of the secrets file this package reads and writes.
const Version = 5

// VersionError is returned for a secrets file of a version that this package does not read.
type VersionError struct{ Got int }

func (e *VersionError) Error() string {
	return fmt.Sprintf("version %d is not supported; chalkos reads version %d only, so generate new secrets with chalkctl gen secrets --cluster <name>", e.Got, Version)
}

// Secrets are one cluster's secrets.
type Secrets struct {
	Version int `json:"version"`
	// Cluster is the cluster the file belongs to. Using the file for another cluster is refused.
	Cluster string `json:"cluster"`
	// Flavor is the flavor from the Cluster document. It is empty for plain images.
	Flavor string `json:"flavor,omitempty"`
	// StoreVersion increases with every write of the file, so that a node's materials say from
	// which version they were made.
	StoreVersion uint64 `json:"storeVersion"`
	// Recipients are the age recipients of an encrypted secrets file. A command that changes the
	// file encrypts it to them again. They are stored inside the file, where nobody can change them
	// without its key.
	Recipients []string `json:"recipients,omitempty"`
	// CA is the cluster CA. It issues client certificates and the node issuer, and signs the lists.
	// Its key never leaves the file. During a rotation, Next is the new CA until the switch, and
	// Accepted has the old one after it.
	CA Material `json:"ca"`
	// NodeIssuer issues the certificates of the cluster's nodes. The nodes that renew these
	// certificates have it too.
	NodeIssuer Material `json:"nodeIssuer"`
	// RecoverySecret is the secret from which each node's recovery key is derived.
	RecoverySecret []byte `json:"recoverySecret"`
	// TrustGeneration increases when the set of what the cluster's nodes trust or refuse changes:
	// in each phase of a CA or node issuer rotation, and with a list update. Nodes report their
	// generation, so chalkctl can refuse a copy of the file that is older than what the nodes have.
	TrustGeneration uint64 `json:"trustGeneration"`
	// Revocations has a cutoff per name, before which certificates are refused. Retired has the
	// names for which certificates are never issued again. Both are signed with the cluster CA.
	Revocations SignedList `json:"revocations"`
	Retired     SignedList `json:"retired"`
	// LongestClientLifetime is the longest validity of any client certificate issued from the file.
	// A cutoff is pruned only once every certificate it refuses has expired.
	LongestClientLifetime Lifetime `json:"longestClientLifetime,omitzero"`
	// Materials are the managed materials that the cluster's images declare, by name.
	Materials map[string]*Material `json:"materials,omitempty"`
	// Rotation is the rotation in progress, or nil.
	Rotation *Rotation `json:"rotation,omitempty"`
	// PendingRevocations are the revocations whose flavor part failed, sorted by name. The
	// cluster's next command runs them again first.
	PendingRevocations []PendingRevocation `json:"pendingRevocations,omitempty"`
	// Initialized records that the cluster was bootstrapped by its flavor. It is nil before that.
	Initialized *Initialized `json:"initialized,omitempty"`
}

// Public is the content of <cluster>.pub.json, the public half of the secrets. It has the
// certificates of the cluster CA and of the node issuer, each with the current one first and then
// the accepted ones. It is used for trust anchors and client files.
type Public struct {
	Version    int      `json:"version"`
	Cluster    string   `json:"cluster"`
	CA         []string `json:"ca"`
	NodeIssuer []string `json:"nodeIssuer"`
}

// ReadPublic decodes <cluster>.pub.json.
func ReadPublic(data []byte) (Public, error) {
	var p Public
	if err := json.Unmarshal(data, &p); err != nil {
		return Public{}, fmt.Errorf("parse the public secrets file: %w", err)
	}
	if p.Version != Version {
		return Public{}, fmt.Errorf("the public secrets file is version %d; chalkos reads version %d only", p.Version, Version)
	}
	if p.Cluster == "" {
		return Public{}, errors.New("the public secrets file names no cluster")
	}
	if len(p.CA) == 0 {
		return Public{}, errors.New("the public secrets file holds no cluster CA")
	}
	if _, err := pki.ParseCertificate([]byte(p.CA[0])); err != nil {
		return Public{}, fmt.Errorf("the public secrets file's cluster CA: %w", err)
	}
	return p, nil
}

// Generate makes a cluster's secrets: a cluster CA, its node issuer, a recovery secret, and empty
// signed lists at trust generation 1. Sync adds the materials.
func Generate(cluster, flavor string, now time.Time) (Secrets, error) {
	ca, err := pki.NewClusterCA(cluster, now)
	if err != nil {
		return Secrets{}, err
	}
	issuer, err := pki.NewNodeIssuer(ca, cluster, now)
	if err != nil {
		return Secrets{}, err
	}
	secret := make([]byte, RecoverySecretSize)
	if _, err := rand.Read(secret); err != nil {
		return Secrets{}, err
	}
	s := Secrets{
		Version: Version, Cluster: cluster, Flavor: flavor, RecoverySecret: secret,
		CA: caMaterial(ca), NodeIssuer: caMaterial(issuer),
	}
	if err := s.startLists(); err != nil {
		return Secrets{}, err
	}
	return s, nil
}

func caMaterial(ca pki.CertKey) Material {
	return Material{Type: materials.X509CA, Current: Value{Certificate: ca.Certificate, Key: ca.Key}}
}

// String returns a redacted summary, so a log line or an error with a Secrets never leaks the
// recovery secret, a private key or a material.
func (s Secrets) String() string {
	subject := "invalid"
	if ca, _, err := s.CA.Current.CertKey().Parse(); err == nil {
		subject = ca.Subject.CommonName
	}
	rotation := ""
	if s.Rotation != nil {
		rotation = ", rotation: " + s.Rotation.String()
	}
	return fmt.Sprintf("clustersecrets.Secrets{version: %d, cluster: %s, storeVersion: %d, trustGeneration: %d, ca: %s, materials: [%s]%s, redacted}",
		s.Version, s.Cluster, s.StoreVersion, s.TrustGeneration, subject, strings.Join(slices.Sorted(maps.Keys(s.Materials)), " "), rotation)
}

// GoString redacts like String, so %#v never prints a secret either.
func (s Secrets) GoString() string {
	return s.String()
}

// Public returns the parts of the secrets that may be published.
func (s Secrets) Public() Public {
	certs := func(m Material) []string {
		out := []string{m.Current.Certificate}
		for _, a := range m.Accepted {
			out = append(out, a.Certificate)
		}
		return out
	}
	return Public{Version: s.Version, Cluster: s.Cluster, CA: certs(s.CA), NodeIssuer: certs(s.NodeIssuer)}
}

// Validate checks the secrets file, including a rotation in progress.
func (s Secrets) Validate() error {
	if s.Version != Version {
		return &VersionError{Got: s.Version}
	}
	if s.Cluster == "" {
		return errors.New("cluster: the secrets file names no cluster")
	}
	if err := s.validateCA(); err != nil {
		return err
	}
	if err := s.validateNodeIssuer(); err != nil {
		return err
	}
	for _, m := range slices.Sorted(maps.Keys(s.Materials)) {
		if err := validateMaterial(s.Materials[m]); err != nil {
			return fmt.Errorf("materials.%s: %w", m, err)
		}
	}
	if len(s.RecoverySecret) != RecoverySecretSize {
		return fmt.Errorf("recoverySecret must be %d bytes", RecoverySecretSize)
	}
	if err := s.validateLists(); err != nil {
		return err
	}
	if err := pki.RequireDistinctCAs(s.cas()...); err != nil {
		return err
	}
	return s.validateRotation()
}

// Encode returns the plaintext secrets file.
func (s Secrets) Encode() ([]byte, error) {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Clone returns a deep copy of the secrets.
func (s Secrets) Clone() (Secrets, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return Secrets{}, err
	}
	var c Secrets
	if err := json.Unmarshal(data, &c); err != nil {
		return Secrets{}, err
	}
	return c, nil
}

// EncodeAs encodes the secrets in the given format: as plaintext, or encrypted to the recipients,
// armored or not.
func (s Secrets) EncodeAs(format Format, recipients ...age.Recipient) ([]byte, error) {
	switch format {
	case FormatJSON:
		return s.Encode()
	case FormatAge:
		return s.Encrypt(recipients...)
	case FormatArmoredAge:
		encrypted, err := s.Encrypt(recipients...)
		if err != nil {
			return nil, err
		}
		var out bytes.Buffer
		w := armor.NewWriter(&out)
		if _, err := w.Write(encrypted); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		return append(out.Bytes(), '\n'), nil
	}
	return nil, fmt.Errorf("unknown format %d", format)
}

// Encrypt encodes the secrets and encrypts them to the recipients.
func (s Secrets) Encrypt(recipients ...age.Recipient) ([]byte, error) {
	plain, err := s.Encode()
	if err != nil {
		return nil, err
	}
	return agefile.Encrypt(plain, recipients...)
}

// Format is how a secrets file is stored.
type Format int

const (
	FormatJSON Format = iota
	FormatAge
	FormatArmoredAge
)

// DetectFormat uses the first bytes of data to tell an age file, binary or armored, from plaintext
// JSON.
func DetectFormat(data []byte) (Format, error) {
	trimmed := bytes.TrimSpace(data)
	switch {
	case bytes.HasPrefix(data, []byte("age-encryption.org/")):
		return FormatAge, nil
	case bytes.HasPrefix(trimmed, []byte(armor.Header)):
		return FormatArmoredAge, nil
	case bytes.HasPrefix(trimmed, []byte("{")):
		return FormatJSON, nil
	}
	return 0, errors.New("the secrets file is neither age-encrypted nor JSON")
}

// Read decodes a secrets file in any format. It calls identities only for age files, so reading
// plaintext never asks for a key.
func Read(data []byte, identities func() ([]age.Identity, error)) (Secrets, error) {
	format, err := DetectFormat(data)
	if err != nil {
		return Secrets{}, err
	}
	plain := data
	if format != FormatJSON {
		plain, err = agefile.Decrypt(data, identities)
		if err != nil {
			return Secrets{}, err
		}
	}
	return ReadJSON(plain)
}

// ReadJSON decodes and validates a plaintext secrets file. It reads the version first, so that a
// file of another version is refused for its version and not for unknown fields.
func ReadJSON(plain []byte) (Secrets, error) {
	var version struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(plain, &version); err != nil {
		return Secrets{}, fmt.Errorf("parse the secrets file: %w", err)
	}
	if version.Version != Version {
		return Secrets{}, fmt.Errorf("secrets file: %w", &VersionError{Got: version.Version})
	}
	var s Secrets
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return Secrets{}, fmt.Errorf("parse the secrets file: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Secrets{}, errors.New("the secrets file must hold a single JSON object")
	}
	if err := s.Validate(); err != nil {
		return Secrets{}, fmt.Errorf("secrets file: %w", err)
	}
	return s, nil
}
