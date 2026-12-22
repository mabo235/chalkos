package chalkbuild

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/imagepull"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Registry says how chalkbuild and chalklab reach a registry from the operator's machine. They use
// the credentials and credential helpers of docker's config, and plain HTTP for a registry on a
// loopback or private address. The flags add a CA and a client certificate. A cluster's Mirror and
// Registry documents are not read, because they describe how the nodes pull.
type Registry struct {
	// CA is a PEM file of the CA certificates that verify the registry. When set, it replaces the
	// system's roots and the cluster CA of the client file.
	CA string
	// ClientFile is an optional client file, as written by chalkctl client new. Its certificate is
	// presented when the registry asks for one. Its cluster CA is trusted in addition to the
	// system's roots, which allows access to a cluster's own registry.
	ClientFile string
}

// AddFlags adds --ca and --client-file to fs.
func (r *Registry) AddFlags(fs *pflag.FlagSet) {
	fs.StringVar(&r.CA, "ca", "", "PEM file of the CA certificates that verify the registry, in place of the system's roots and the client file's cluster CA")
	fs.StringVar(&r.ClientFile, "client-file", "", "client file, as chalkctl client new writes it, whose certificate is presented to a registry that asks for one and whose cluster CA verifies the registry beside the system's roots")
}

// Source returns the source for ref with r's client certificate and CA. Credentials and the use of
// plain HTTP come from ociimage.KeychainSource. Without a CA in r, the registry is verified by the
// system's roots and the client file's cluster CA.
func (r Registry) Source(ref string) (ociimage.Source, error) {
	src, err := ociimage.KeychainSource(ref)
	if err != nil {
		return ociimage.Source{}, err
	}
	if r.ClientFile != "" {
		c, err := clientfile.Read(r.ClientFile)
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file: %w", err)
		}
		cert, err := c.TLSCertificate()
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file %s: %w", r.ClientFile, err)
		}
		src.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
		if src.RootCAs, err = withClusterCA(c.ClusterCA); err != nil {
			return ociimage.Source{}, fmt.Errorf("--client-file %s: %w", r.ClientFile, err)
		}
	}
	if r.CA != "" {
		data, err := os.ReadFile(r.CA)
		if err != nil {
			return ociimage.Source{}, fmt.Errorf("--ca: %w", err)
		}
		if src.RootCAs, err = pki.BundlePool(string(data)); err != nil {
			return ociimage.Source{}, fmt.Errorf("--ca %s: %w", r.CA, err)
		}
	}
	return src, nil
}

// withClusterCA returns the system's roots plus the cluster CA bundle of a client file.
func withClusterCA(bundle string) (*x509.CertPool, error) {
	certs, err := pki.ParseBundle(bundle)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool, nil
}

// Sources returns Source's result as a list of one, for fleet.Options.Sources.
func (r Registry) Sources(ref string) ([]ociimage.Source, error) {
	src, err := r.Source(ref)
	if err != nil {
		return nil, err
	}
	return []ociimage.Source{src}, nil
}

// Pull pulls the image ref, given by tag or digest, into dir. If ref is an index, it pulls the image
// for architecture. It writes an image directory with imagepull.Directory, or with layout the
// registry's OCI layout with imagepull.Layout.
func (r Registry) Pull(ctx context.Context, ref, architecture, dir string, layout bool) (imagepull.Pulled, error) {
	src, err := r.Source(ref)
	if err != nil {
		return imagepull.Pulled{}, err
	}
	if layout {
		return imagepull.Layout(ctx, ref, architecture, dir, src)
	}
	return imagepull.Directory(ctx, ref, architecture, dir, src)
}

// Push pushes the image's manifests to ref and returns the root manifest's reference by digest.
func (r Registry) Push(ctx context.Context, ms *ociimage.Manifests, ref string) (string, error) {
	src, err := r.Source(ref)
	if err != nil {
		return "", err
	}
	return ociimage.Push(ctx, ms, ref, src)
}
