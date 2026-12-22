package ociimage

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

// Reader is the identity used to read images from registries. It supplies what ca: cluster and
// clientCertificate: cluster mean in a Registry, and the credentials for hosts whose Registry has
// none.
type Reader struct {
	// Keychain authenticates to a host if its Registry has no username, or if the reader does not
	// have the password. If nil, such a host is read anonymously.
	Keychain authn.Keychain
	// ClusterCAs verify a host whose Registry sets ca: cluster. If nil, verification of such a host
	// always fails.
	ClusterCAs *x509.CertPool
	// Certificate is presented to a host whose Registry sets clientCertificate: cluster. If nil,
	// none is presented.
	Certificate func(*tls.CertificateRequestInfo) (*tls.Certificate, error)
}

// RegistrySources returns the sources for reading or pulling ref, in order: each endpoint of the
// Mirror in regs for ref's registry, then the registry itself. Authentication, verification and the
// client certificate of each source follow the Registry for its own host, under any name of that
// host. rd supplies what the Registry leaves to the reader.
//
// Credentials are only sent to their own host and the token service it names. A mirror never gets
// those of the registry it mirrors. A host that the registry redirects to does not get them either,
// because go-containerregistry sends no Authorization there.
//
// chalkd passes no keychain and has every password, so it only authenticates with Registry
// documents. chalkctl and the chalkos controller read documents without the values of Secrets. For
// a Registry with a username but no password, they use their keychain.
func RegistrySources(ref string, regs config.Registries, rd Reader) ([]Source, error) {
	r, err := ParseReference(ref)
	if err != nil {
		return nil, err
	}
	source := func(endpoint, host string) (Source, error) {
		l, _ := regs.Login(host)
		s := Source{Endpoint: endpoint, Auth: authn.Anonymous, Insecure: l.Insecure}
		switch {
		case l.Username != "" && l.Password != "":
			s.Auth = &authn.Basic{Username: l.Username, Password: l.Password}
		case rd.Keychain != nil:
			reg, err := name.NewRegistry(host)
			if err != nil {
				return Source{}, err
			}
			if s.Auth, err = rd.Keychain.Resolve(reg); err != nil {
				return Source{}, fmt.Errorf("the credentials of %s: %w", host, err)
			}
		}
		switch l.CA {
		case "":
		case config.CAFromCluster:
			s.RootCAs = rd.ClusterCAs
			if s.RootCAs == nil {
				s.RootCAs = x509.NewCertPool() // a reader without cluster CAs verifies nothing
			}
		default:
			s.RootCAs = x509.NewCertPool()
			s.RootCAs.AppendCertsFromPEM([]byte(l.CA)) // RegistriesOf parsed it
		}
		if l.ClientCertificate {
			s.Certificate = rd.Certificate
		}
		return s, nil
	}
	var out []Source
	reg := r.Context().RegistryStr()
	for _, e := range regs.Endpoints(reg) {
		u, _ := url.Parse(e) // RegistriesOf checked the endpoint
		s, err := source(e, u.Host)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	s, err := source("", reg)
	if err != nil {
		return nil, err
	}
	return append(out, s), nil
}
