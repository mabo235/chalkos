package config

import (
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/imageref"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// CAFromCluster is the value of a Registry's ca and clientCertificate that means the reader's own
// cluster CA.
const CAFromCluster = "cluster"

// RegistryCredentials are the settings from a Registry document for its host. Username and Password
// are empty for anonymous access. Insecure allows plain HTTP to the host.
type RegistryCredentials struct {
	Host, Username, Password string
	Insecure                 bool
	// CA verifies the host's certificate. Empty means the system's roots, and CAFromCluster means
	// the reader's cluster CAs. Any other value is PEM certificates, which RegistriesOf has parsed.
	CA string
	// ClientCertificate says whether the reader presents its certificate from its cluster CA to the
	// host.
	ClientCertificate bool
}

// RegistryMirror is the content of a Mirror document: the endpoints that chalkd and containerd try
// in order before the registry itself.
type RegistryMirror struct {
	Registry  string
	Endpoints []string
}

// Registries are a node's Registry and Mirror documents, each list in document order.
type Registries struct {
	Logins  []RegistryCredentials
	Mirrors []RegistryMirror
}

// RegistriesOf returns the Registry and Mirror documents in docs. Passwords are read through
// secret, or left empty if secret is nil. It needs no image defaults, so chalkd can use it on an
// upgrade's config before checking that config against the image. It refuses:
//
//   - two documents for the same registry, even under different names such as docker.io and
//     index.docker.io;
//   - a ca that is neither CAFromCluster nor PEM certificates;
//   - an endpoint with a user in its URL;
//   - plain HTTP, unless the host's Registry allows it.
func RegistriesOf(docs Documents, secret func(SecretRef) (string, bool)) (Registries, error) {
	var r Registries
	type named struct {
		doc  Document
		host string
	}
	logins := map[string]named{}
	for _, d := range docs.Of(OCIAPI, "Registry") {
		var spec registrySpec
		if err := d.DecodeSpec(&spec); err != nil {
			return Registries{}, err
		}
		reg, err := imageref.RegistryHost(spec.Host)
		if err != nil {
			return Registries{}, fmt.Errorf("%s: host %q: %w", d, spec.Host, err)
		}
		if other, ok := logins[reg]; ok {
			if other.host == spec.Host {
				return Registries{}, fmt.Errorf("%s and %s both name the host %s; give one Registry document per host", other.doc, d, spec.Host)
			}
			return Registries{}, fmt.Errorf("%s and %s name the same registry %s, as %s and %s; give one Registry document per host", other.doc, d, reg, other.host, spec.Host)
		}
		logins[reg] = named{d, spec.Host}
		c := RegistryCredentials{Host: spec.Host, Insecure: spec.Insecure}
		if spec.Username != nil {
			c.Username = *spec.Username
		}
		if spec.Password != nil && secret != nil {
			ref := spec.Password.SecretRef
			v, ok := secret(ref)
			if !ok {
				return Registries{}, fmt.Errorf("%s names key %q of Secret %q, which the config does not hold", d, ref.Key, ref.Name)
			}
			c.Password = v
		}
		if spec.CA != nil {
			if *spec.CA != CAFromCluster {
				if _, err := pki.ParseBundle(*spec.CA); err != nil {
					return Registries{}, fmt.Errorf("%s: ca: %w", d, err)
				}
			}
			c.CA = *spec.CA
		}
		c.ClientCertificate = spec.ClientCertificate != nil && *spec.ClientCertificate == CAFromCluster
		r.Logins = append(r.Logins, c)
	}
	mirrors := map[string]named{}
	for _, d := range docs.Of(OCIAPI, "Mirror") {
		var spec mirrorSpec
		if err := d.DecodeSpec(&spec); err != nil {
			return Registries{}, err
		}
		reg, err := imageref.RegistryHost(spec.Registry)
		if err != nil {
			return Registries{}, fmt.Errorf("%s: registry %q: %w", d, spec.Registry, err)
		}
		if other, ok := mirrors[reg]; ok {
			if other.host == spec.Registry {
				return Registries{}, fmt.Errorf("%s and %s both mirror %s; give one Mirror document per registry", other.doc, d, spec.Registry)
			}
			return Registries{}, fmt.Errorf("%s and %s mirror the same registry %s, as %s and %s; give one Mirror document per registry", other.doc, d, reg, other.host, spec.Registry)
		}
		mirrors[reg] = named{d, spec.Registry}
		for _, e := range spec.Endpoints {
			u, err := url.Parse(e)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
				return Registries{}, fmt.Errorf("%s: the endpoint %q is no http:// or https:// URL", d, e)
			}
			if u.User != nil {
				return Registries{}, fmt.Errorf("%s: the endpoint %q holds a user; give the credentials of %s in its Registry instead", d, u.Redacted(), u.Host)
			}
			if _, err := imageref.RegistryHost(u.Host); err != nil {
				return Registries{}, fmt.Errorf("%s: the endpoint %s: %w", d, e, err)
			}
			if l, ok := r.Login(u.Host); u.Scheme == "http" && (!ok || !l.Insecure) {
				return Registries{}, fmt.Errorf("%s: the endpoint %s is plain HTTP, which nothing authenticates; give %s a Registry with insecure: true to allow it", d, e, u.Host)
			}
		}
		r.Mirrors = append(r.Mirrors, RegistryMirror(spec))
	}
	return r, nil
}

// Login returns the Registry for host, under any of its names, and whether there is one.
func (r Registries) Login(host string) (RegistryCredentials, bool) {
	reg, err := imageref.RegistryHost(host)
	if err != nil {
		return RegistryCredentials{}, false
	}
	for _, l := range r.Logins {
		if h, _ := imageref.RegistryHost(l.Host); h == reg {
			return l, true
		}
	}
	return RegistryCredentials{}, false
}

// Endpoints returns the endpoints of the Mirror for host, under any of its names, or none if there
// is no Mirror.
func (r Registries) Endpoints(host string) []string {
	reg, err := imageref.RegistryHost(host)
	if err != nil {
		return nil
	}
	for _, m := range r.Mirrors {
		if h, _ := imageref.RegistryHost(m.Registry); h == reg {
			return m.Endpoints
		}
	}
	return nil
}

// EndpointRoot returns the path of the registry API at a Mirror endpoint whose URL path is p. That
// is p itself if it has a v2 segment, else <p>/v2. override reports whether containerd needs
// override_path = true, which is the case for a root that does not end in /v2.
func EndpointRoot(p string) (root string, override bool) {
	p = path.Clean("/" + p)
	if slices.Contains(strings.Split(p, "/"), "v2") {
		return p, !strings.HasSuffix(p, "/v2")
	}
	return strings.TrimSuffix(p, "/") + "/v2", false
}

// HostEndpoint is an endpoint that containerd tries for a registry before those of its Mirror. The
// path in URL is the root of the registry API if OverridePath is set, else the prefix of /v2. CA is
// the file with the CAs that verify the endpoint, empty for the system's. Client is the file with
// the client certificate chain and key that containerd presents, empty for none.
type HostEndpoint struct {
	URL          string
	OverridePath bool
	CA, Client   string
}

// HostsTOML returns containerd's hosts.toml files, keyed by the directory below config_path where
// containerd looks them up. There is one for each registry named in first or in a Mirror, and for
// each Registry that allows plain HTTP. first may use any name of a registry.
//
// containerd tries the endpoints from first, then those of the Mirror in order, then the registry
// itself. An endpoint that occurs twice is written only the first time, so an endpoint from first
// keeps its CA and client file. A Mirror endpoint whose path is the API root, according to
// EndpointRoot, gets override_path.
func (r Registries) HostsTOML(first map[string][]HostEndpoint) map[string]string {
	before := map[string][]HostEndpoint{}
	for host, endpoints := range first {
		if reg, err := imageref.RegistryHost(host); err == nil {
			before[reg] = append(before[reg], endpoints...)
		}
	}
	out := map[string]string{}
	add := func(host string) {
		// This cannot fail: RegistriesOf checked the hosts of Mirror and Registry documents, and
		// the keys of before come from RegistryHost.
		reg, _ := imageref.RegistryHost(host)
		dir, server := reg, reg
		if reg == imageref.DockerHub {
			dir, server = "docker.io", "registry-1.docker.io"
		}
		if _, ok := out[dir]; ok {
			return
		}
		scheme := "https"
		if l, ok := r.Login(reg); ok && l.Insecure {
			scheme = "http"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "server = %q\n", scheme+"://"+server)
		endpoints := before[reg]
		for _, e := range r.Endpoints(reg) {
			u, _ := url.Parse(e) // RegistriesOf checked it
			_, override := EndpointRoot(u.Path)
			endpoints = append(endpoints, HostEndpoint{URL: e, OverridePath: override})
		}
		written := map[string]bool{}
		for _, e := range endpoints {
			if written[e.URL] {
				continue
			}
			written[e.URL] = true
			fmt.Fprintf(&b, "\n[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n", e.URL)
			if e.OverridePath {
				b.WriteString("  override_path = true\n")
			}
			if e.CA != "" {
				fmt.Fprintf(&b, "  ca = %q\n", e.CA)
			}
			if e.Client != "" {
				fmt.Fprintf(&b, "  client = %q\n", e.Client)
			}
		}
		out[dir] = b.String()
	}
	for _, m := range r.Mirrors {
		add(m.Registry)
	}
	for _, reg := range slices.Sorted(maps.Keys(before)) {
		add(reg)
	}
	for _, l := range r.Logins {
		if l.Insecure {
			add(l.Host)
		}
	}
	return out
}
