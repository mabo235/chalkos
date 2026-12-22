package chalkctl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// bootstrapClientUsage is the help text of --bootstrap-client.
const bootstrapClientUsage = "PEM file of a bootstrap client, a client certificate of a Bootstrap CA and its key as chalkbuild bootstrap-ca client writes it, to present to a node in maintenance mode whose image carries that CA, besides those of the Cluster's spec.bootstrapClients; may be repeated"

// maintenanceClients are the client certificates chalkctl offers to a node in maintenance mode, and
// their names for messages. The order is:
//
//  1. the bootstrap clients in the Cluster's spec.bootstrapClients
//  2. those of --bootstrap-client
//  3. the certificate of chalkctl's credentials
//
// A node whose image has a Bootstrap CA gets the first certificate issued by that CA. Any other
// node gets the last one.
type maintenanceClients struct {
	certs []tls.Certificate
	names []string
}

// maintenanceClients reads the bootstrap clients of the Cluster c and of the --bootstrap-client
// files, and adds the certificate of creds. c is nil without cluster files, and creds may be nil.
func (a *app) maintenanceClients(c *fleet.Cluster, docs *fleet.Documents, files []string, creds *credentials) (maintenanceClients, error) {
	var m maintenanceClients
	if c != nil {
		for _, path := range c.BootstrapClientFiles() {
			if err := a.addBootstrapClient(&m, path, docs.Display(path)); err != nil {
				return m, fmt.Errorf("Cluster %s: spec.bootstrapClients: %w", c.Name(), err)
			}
		}
	}
	for _, path := range files {
		if err := a.addBootstrapClient(&m, path, path); err != nil {
			return m, fmt.Errorf("--bootstrap-client: %w", err)
		}
	}
	if creds != nil && creds.cert != nil {
		name := "chalkctl's admin certificate of the secrets file"
		if creds.secrets == nil {
			name = "the client file " + creds.configPath
		}
		m.certs = append(m.certs, *creds.cert)
		m.names = append(m.names, name)
	}
	return m, nil
}

// addressClients returns the clients to offer to a node that is known only by its address. These
// are the bootstrap clients of the Cluster of --cluster, or of the only Cluster in the cluster
// files, and those of p. The certificate of the secrets file or client file in n follows, if one is
// given.
func (a *app) addressClients(ctx context.Context, n flavor.NodeFlags, p pinFlags) (maintenanceClients, error) {
	var creds *credentials
	if n.Secrets.Path != "" || n.Client != "" {
		var err error
		if creds, err = a.loadCredentials(ctx, n.Secrets, n.Client); err != nil {
			return maintenanceClients{}, err
		}
	}
	docs, err := a.loadDocuments(ctx, n.ClusterFlags)
	if err != nil {
		return maintenanceClients{}, err
	}
	var c *fleet.Cluster
	if docs != nil {
		// With several Clusters and no --cluster, use none of their clients, because the machine
		// does not belong to a cluster yet.
		if c, err = chooseCluster(docs, n.ClusterFlags, nil); err != nil && n.Cluster != "" {
			return maintenanceClients{}, err
		}
	}
	return a.maintenanceClients(c, docs, p.bootstrapClients, creds)
}

// addBootstrapClient adds the bootstrap client in the file at path. Messages call the file display.
// An expired client only gives a warning here; a node with its Bootstrap CA refuses it.
func (a *app) addBootstrapClient(m *maintenanceClients, path, display string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	a.warnReadable(path, "a private key")
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return fmt.Errorf("the bootstrap client %s: %w", display, err)
	}
	leaf, err := leafOf(cert)
	if err != nil {
		return fmt.Errorf("the bootstrap client %s: %w", display, err)
	}
	if !time.Now().Before(leaf.NotAfter) {
		fmt.Fprintf(a.stderr, "chalkctl: warning: the bootstrap client %s expired on %s; issue a new one with chalkbuild bootstrap-ca client\n", display, leaf.NotAfter.UTC().Format(time.DateOnly))
	}
	m.certs = append(m.certs, cert)
	m.names = append(m.names, fmt.Sprintf("the bootstrap client %s (%s)", leaf.Subject.CommonName, display))
	return nil
}

// trust returns t with the clients added. A node in maintenance mode whose image has a Bootstrap CA
// says which CAs it accepts. chalkctl then prints once, on standard error, which client it
// presented. node is the node's name or address for that message.
func (a *app) trust(t sdk.Trust, m maintenanceClients, node string) sdk.Trust {
	if len(m.certs) == 0 {
		return t
	}
	t.ClientCertificates = m.certs
	var once sync.Once
	t.Presented = func(i int) {
		once.Do(func() {
			ca := "?"
			if leaf, err := leafOf(m.certs[i]); err == nil {
				ca = leaf.Issuer.CommonName
			}
			fmt.Fprintf(a.stderr, "chalkctl: %s accepts installers of the Bootstrap CA %s: presenting %s\n", node, ca, m.names[i])
		})
	}
	return t
}

// leafOf returns the parsed certificate of cert.
func leafOf(cert tls.Certificate) (*x509.Certificate, error) {
	if cert.Leaf != nil {
		return cert.Leaf, nil
	}
	return x509.ParseCertificate(cert.Certificate[0])
}

// bootstrapRemedy is added to the error that a node accepts only installers of another Bootstrap
// CA. It says where to put a bootstrap client.
const bootstrapRemedy = "; add a client of the node's Bootstrap CA to the Cluster's spec.bootstrapClients, or pass it with --bootstrap-client"
