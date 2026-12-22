package chalkctl

import (
	"context"
	"crypto/tls"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

// registryReader returns the reader for images in registries. It uses the default keychain, plus
// the cluster CAs and the certificate of the credentials with which cmd connects to nodes.
//
// A command that connects to no node, such as validate, uses the contexts' client file if there is
// one, see contextCredentials. It never reads a secrets file for this. If there are no credentials
// or they cannot be loaded, the reader uses only the keychain, and the returned error says why
// loading failed.
func (a *app) registryReader(ctx context.Context, cmd *cobra.Command) (ociimage.Reader, error) {
	r := ociimage.Reader{Keychain: authn.DefaultKeychain}
	s, client, ok, err := a.credentialFlags(ctx, cmd)
	if !ok || err != nil {
		return r, err
	}
	creds, err := a.loadCredentials(ctx, s, client)
	if err != nil {
		return r, err
	}
	roots, err := creds.roots()
	if err != nil {
		return r, err
	}
	cert := creds.cert
	r.ClusterCAs = roots
	r.Certificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
	return r, nil
}

// credentialFlags returns the arguments of loadCredentials for cmd, taken from its --secrets,
// --identity, --file, --cluster and --client flags. For a command without --secrets and --client,
// client is the contexts' client file for its cluster. ok is false if there is none.
func (a *app) credentialFlags(ctx context.Context, cmd *cobra.Command) (s flavor.SecretsFlags, client string, ok bool, err error) {
	flags := cmd.Flags()
	f := clusterFlagsOf(cmd)
	if flags.Lookup("file") != nil {
		s.Cluster = &f
	}
	if flags.Lookup("secrets") == nil && flags.Lookup("client") == nil {
		sel, err := a.selectionOf(ctx, cmd)
		if err != nil {
			return s, "", false, err
		}
		chosen := f.Cluster
		if flags.Lookup("file") != nil {
			if c, _ := a.chosenCluster(ctx, f); c != nil {
				chosen = c.Name()
			}
		}
		name, client, _, err := a.contextCredentials(sel, f, chosen, clientOnly)
		a.clientContext = name
		return s, client, client != "" && err == nil, err
	}
	s.Path = lookupValue(flags.Lookup("secrets"))
	if flags.Lookup("identity") != nil {
		s.Identities, _ = flags.GetStringArray("identity")
	}
	return s, lookupValue(flags.Lookup("client")), true, nil
}
