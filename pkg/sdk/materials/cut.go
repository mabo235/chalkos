package materials

import (
	"crypto"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"time"

	"cel.dev/cel-go/cel"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
)

var stringsType = reflect.TypeOf([]string{})

// Node is the part of a node that the expressions of shares and leaves can read: its name, its
// static addresses and its role in its cluster.
type Node struct {
	Name      string
	Addresses []string
	Role      sdkflavor.Role
}

// Cut returns the materials that a node receives from its cluster, sorted by name. Each share whose
// to expression selects the node adds:
//   - key: materials with their keys and accepted values
//   - trust: materials as certificates or public keys only
//   - leaves: a new leaf for each, issued at now
//
// A material shared both ways is delivered with its key. Nil declarations return nil.
func Cut(s clustersecrets.Secrets, d *materials.Declarations, n Node, now time.Time) (*nodev1.Materials, error) {
	if d == nil {
		return nil, nil
	}
	cluster := s.Cluster
	if missing := s.Missing(d); len(missing) > 0 {
		var names []string
		for _, m := range missing {
			names = append(names, fmt.Sprintf("%s (%s)", m.Material, m.Type))
		}
		return nil, fmt.Errorf("cluster %s: the secrets file lacks declared materials: %s. Generate them with chalkctl secrets sync --cluster %s",
			cluster, strings.Join(names, ", "), cluster)
	}
	e, err := env()
	if err != nil {
		return nil, err
	}
	keyed, trusted, leaves := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, share := range d.Shares {
		to, err := evalBool(e, fmt.Sprintf("shares[%d].to", i), share.To, n)
		if err != nil {
			return nil, err
		}
		if !to {
			continue
		}
		for _, name := range share.Key {
			keyed[name] = true
		}
		for _, name := range share.Trust {
			trusted[name] = true
		}
		for _, name := range share.Leaves {
			leaves[name] = true
		}
	}
	out := &nodev1.Materials{Cluster: cluster, StoreVersion: s.StoreVersion}
	for name := range keyed {
		delete(trusted, name)
	}
	// Effective gives the material as nodes receive it: during a rotation's accept phase, the next
	// value is accepted alongside the current one.
	for _, set := range []struct {
		names map[string]bool
		key   bool
	}{{keyed, true}, {trusted, false}} {
		for _, name := range slices.Sorted(maps.Keys(set.names)) {
			material, err := s.Effective(name)
			if err != nil {
				return nil, err
			}
			m, err := deliver(name, material, set.key)
			if err != nil {
				return nil, err
			}
			if m.Type == string(materials.X509CA) {
				m.CrossSigned = []byte(s.CrossSignedOf(name))
			}
			out.Materials = append(out.Materials, m)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(leaves)) {
		m, err := issue(e, name, d.Leaves[name], s, n, now)
		if err != nil {
			return nil, err
		}
		out.Materials = append(out.Materials, m)
	}
	slices.SortFunc(out.Materials, func(a, b *nodev1.Material) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// deliver converts a material to the form a node receives. With key set it includes the private
// key, otherwise only the certificate or public key.
func deliver(name string, m clustersecrets.Material, key bool) (*nodev1.Material, error) {
	out := &nodev1.Material{Name: name, Type: string(m.Type)}
	fail := func(err error) (*nodev1.Material, error) {
		return nil, fmt.Errorf("material %s: %w", name, err)
	}
	switch m.Type {
	case materials.X509CA:
		out.Current = []byte(m.Current.Certificate)
		if key {
			out.Current = append(out.Current, m.Current.Key...)
		}
		for _, a := range m.Accepted {
			out.Accepted = append(out.Accepted, []byte(a.Certificate))
		}
	case materials.SigningKey:
		if key {
			out.Current = []byte(m.Current.Key)
		} else {
			public, err := publicKey(m.Current.Key)
			if err != nil {
				return fail(err)
			}
			out.Current = []byte(public)
		}
		for _, a := range m.Accepted {
			out.Accepted = append(out.Accepted, []byte(a.PublicKey))
		}
	case materials.NamedSymmetricKey:
		k, err := base64.StdEncoding.DecodeString(m.Current.Key)
		if err != nil {
			return fail(err)
		}
		out.Current, out.CurrentName = k, m.Current.Name
		for _, a := range m.Accepted {
			k, err := base64.StdEncoding.DecodeString(a.Key)
			if err != nil {
				return fail(err)
			}
			data, err := json.Marshal(materials.NamedKey{Name: a.Name, Key: k})
			if err != nil {
				return fail(err)
			}
			out.Accepted = append(out.Accepted, data)
		}
	case materials.Random:
		out.Current = m.Current.Value
		for _, a := range m.Accepted {
			out.Accepted = append(out.Accepted, a.Value)
		}
	default:
		return fail(fmt.Errorf("unknown type %q", m.Type))
	}
	return out, nil
}

// publicKey returns the PEM public key of a PEM PKCS#8 private key.
func publicKey(private string) (string, error) {
	block, _ := pem.Decode([]byte(private))
	if block == nil {
		return "", fmt.Errorf("the key is no PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return "", fmt.Errorf("the key cannot sign")
	}
	der, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// issue issues the node's leaf at now, from the x509-ca that its spec refers to.
func issue(e *cel.Env, name string, spec materials.LeafSpec, sec clustersecrets.Secrets, n Node, now time.Time) (*nodev1.Material, error) {
	at := "leaves." + name
	lifetime, err := materials.ParseLifetime(spec.Lifetime)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	leaf := pki.Leaf{Organization: spec.Subject.Organizations, Server: slices.Contains(spec.Usages, "server"), Client: slices.Contains(spec.Usages, "client"), Validity: lifetime}
	if leaf.CommonName, err = evalString(e, at+".subject.commonName", spec.Subject.CommonName, n); err != nil {
		return nil, err
	}
	if leaf.DNSNames, err = evalStrings(e, at+".dnsNames", spec.DNSNames, n); err != nil {
		return nil, err
	}
	ips, err := evalStrings(e, at+".ipAddresses", spec.IPAddresses, n)
	if err != nil {
		return nil, err
	}
	for _, s := range ips {
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, fmt.Errorf("%s.ipAddresses: %q is no IP address", at, s)
		}
		leaf.IPs = append(leaf.IPs, ip)
	}
	ck, err := pki.IssueLeaf(sec.Materials[spec.From].Current.CertKey(), leaf, now)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	return &nodev1.Material{Name: name, Type: string(materials.Leaf), Leaf: []byte(ck.Certificate + ck.Key)}, nil
}
