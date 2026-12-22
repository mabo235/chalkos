package chalkctl

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// credentials are what chalkctl uses to authenticate to nodes and to verify them. They come from
// the secrets file, with an admin certificate chalkctl issues itself, or from a client file.
type credentials struct {
	// secrets is set when the credentials come from the secrets file. secretsName is the file's
	// name for messages, such as the one about a stale file. It is empty when the secrets came from
	// standard input.
	secrets     *clustersecrets.Secrets
	secretsName string
	// config is set when the credentials come from a client file, and configPath is the file's
	// path.
	config     *clientfile.Config
	configPath string
	cert       *tls.Certificate
	// clusterCA contains the PEM certificates of the cluster CAs that verify the nodes.
	clusterCA string
}

// role returns the role the credentials grant. That is admin for the secrets file, and otherwise
// the role in the client file's certificate, or empty if it has none.
func (c *credentials) role() pki.Role {
	if c.secrets != nil {
		return pki.RoleAdmin
	}
	if c.config == nil {
		return ""
	}
	leaf, err := c.config.Leaf()
	if err != nil {
		return ""
	}
	role, _ := pki.RoleOf(leaf)
	return role
}

// roots returns a pool with the cluster CAs.
func (c *credentials) roots() (*x509.CertPool, error) {
	pool, err := pki.BundlePool(c.clusterCA)
	if err != nil {
		return nil, fmt.Errorf("the cluster CA: %w", err)
	}
	return pool, nil
}

// secretCredentials returns credentials from the secrets file. The cluster CA issues a new admin
// certificate for this run of chalkctl.
func secretCredentials(s clustersecrets.Secrets) (*credentials, error) {
	cert, err := sdk.AdminCertificate(s, "chalkctl", time.Now())
	if err != nil {
		return nil, err
	}
	return &credentials{secrets: &s, cert: cert, clusterCA: s.CABundle()}, nil
}

// loadSecretCredentials reads the secrets file and returns its credentials.
func (a *app) loadSecretCredentials(ctx context.Context, s flavor.SecretsFlags) (*credentials, error) {
	secrets, err := a.loadSecrets(ctx, s)
	if err != nil {
		return nil, err
	}
	c, err := secretCredentials(secrets)
	if err != nil {
		return nil, err
	}
	if path, _ := a.secretsPath(ctx, s); path != "-" {
		c.secretsName = filepath.Base(path)
	}
	return c, nil
}

// trustGeneration returns the trust generation of the secrets file and the file's name. A command
// refuses to deliver from the file when a node has a newer generation. The generation is zero for a
// client file.
func (c *credentials) trustGeneration() (uint64, string) {
	if c == nil || c.secrets == nil {
		return 0, ""
	}
	return c.secrets.TrustGeneration, c.secretsName
}

// expiresSoon reports whether a client file's certificate is in the last third of its lifetime.
// chalkctl then warns.
func expiresSoon(leaf *x509.Certificate, now time.Time) bool {
	return leaf.NotAfter.Sub(now) < leaf.NotAfter.Sub(leaf.NotBefore)/3
}

// loadCredentials loads the credentials of a command that can run with a client file, from either
// --client or --secrets. Giving both is an error. If the user gave neither, chooseCredentials has
// already filled in one of them.
func (a *app) loadCredentials(ctx context.Context, s flavor.SecretsFlags, client string) (*credentials, error) {
	switch {
	case client != "" && s.Path != "":
		return nil, cli.Usagef("pass --secrets or --client, not both")
	case client != "":
		return a.clusterConfigCredentials(ctx, s, client)
	case s.Path != "":
		return a.loadSecretCredentials(ctx, s)
	}
	return nil, errors.New("there are no credentials: pass --client or --secrets, or select a context that holds them (chalkctl context list shows the contexts)")
}

// clusterConfigCredentials reads the client file at path. It refuses a file of another cluster than
// the command's, if the command has one.
func (a *app) clusterConfigCredentials(ctx context.Context, s flavor.SecretsFlags, path string) (*credentials, error) {
	c, err := a.configCredentials(path)
	if err != nil || s.Cluster == nil {
		return c, err
	}
	name := s.Cluster.Cluster
	if chosen, err := a.chosenCluster(ctx, *s.Cluster); err == nil && chosen != nil {
		name = chosen.Name()
	}
	if name != "" && c.config.Cluster != name {
		if a.clientContext != "" {
			return nil, fmt.Errorf("the client of context %s is of cluster %s, not %s; issue one of %s with chalkctl client new --cluster %s", a.clientContext, c.config.Cluster, name, name, name)
		}
		return nil, fmt.Errorf("the client file %s is of cluster %s, not %s; issue one of %s with chalkctl client new --cluster %s", path, c.config.Cluster, name, name, name)
	}
	return c, nil
}

// configCredentials reads a client file. It refuses an expired certificate and warns in the last
// third of its lifetime.
func (a *app) configCredentials(path string) (*credentials, error) {
	c, err := clientfile.Read(path)
	if err != nil {
		return nil, err
	}
	a.warnReadable(path, "a private key")
	leaf, err := c.Leaf()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	expires := leaf.NotAfter.UTC().Format(time.DateOnly)
	what, reissue := "the certificate of "+path, "issue a new one with chalkctl client new"
	if a.clientContext != "" {
		what, reissue = "the client of context "+a.clientContext, "reissue it with chalkctl client new --context "+a.clientContext
	}
	switch {
	case !now.Before(leaf.NotAfter):
		return nil, fmt.Errorf("%s expired on %s; %s", what, expires, reissue)
	case expiresSoon(leaf, now):
		fmt.Fprintf(a.stderr, "chalkctl: warning: %s expires on %s; %s\n", what, expires, reissue)
	}
	cert, err := c.TLSCertificate()
	if err != nil {
		return nil, err
	}
	return &credentials{config: &c, configPath: path, cert: cert, clusterCA: c.ClusterCA}, nil
}

// clientValidity is the default lifetime of a client file's certificate for each role. A client can
// be reissued from the secrets file at any time, so more powerful roles get shorter lifetimes. A
// reader's lasts a year, for dashboards.
var clientValidity = map[pki.Role]time.Duration{
	pki.RoleAdmin:    30 * 24 * time.Hour,
	pki.RoleOperator: 90 * 24 * time.Hour,
	pki.RoleReader:   365 * 24 * time.Hour,
}

type clientNewFlags struct {
	cluster       flavor.ClusterFlags
	secrets       flavor.SecretsFlags
	name, role    string
	out, certsDir string
	ttl           time.Duration
	overwrite     bool
}

func (a *app) clientNewCommand() *cobra.Command {
	var f clientNewFlags
	annotations := flavor.Meta{Credentials: flavor.SecretsFile}.Annotations()
	annotations[newContextAnnotation] = "true"
	cmd := a.command(&cobra.Command{
		Use:         "new",
		Short:       "Issue a client, which operates the cluster without the secrets file, into a context",
		Long:        clientNewLong,
		Example:     clientNewExample,
		Args:        cli.NoArgs,
		Annotations: annotations,
	}, func(a *app, ctx context.Context, pos []string) error { return a.clientNew(ctx, f, pos) })
	fs := cmd.Flags()
	f.cluster.Register(fs)
	f.secrets.Cluster = &f.cluster
	f.secrets.Register(fs)
	fs.StringVar(&f.name, "name", "", "the user's name, which the certificate carries (default the name of the client the context holds)")
	fs.StringVar(&f.role, "role", "", "the role the certificate grants: admin, operator or reader (default the role of the client the context holds)")
	fs.DurationVar(&f.ttl, "ttl", 0, "validity of the certificate (default 720h for an admin, 2160h for an operator, 8760h for a reader)")
	fs.StringVar(&f.out, "out", "", "client file to write instead of a context, to hand over")
	fs.StringVar(&f.certsDir, "certs-dir", "", "directory to write client.cert, client.key and ca.crt to instead of a context, as containers' certs.d and skopeo's --dest-cert-dir read them")
	fs.BoolVar(&f.overwrite, "overwrite", false, "replace an existing --out file or --certs-dir key")
	return cmd
}

// clientNew issues a client from the cluster's secrets file: a new key with a certificate for the
// role, and the cluster CA. It writes the client to a context, replacing any client there, or to
// the file of --out or the directory of --certs-dir.
func (a *app) clientNew(ctx context.Context, f clientNewFlags, _ []string) error {
	named := contextNamed(ctx)
	given := 0
	for _, v := range []string{f.out, f.certsDir, named} {
		if v != "" {
			given++
		}
	}
	if given > 1 {
		return cli.Usagef("pass one of --out, --certs-dir and --context")
	}
	if f.overwrite && f.out == "" && f.certsDir == "" {
		return cli.Usagef("--overwrite replaces an --out file or a --certs-dir key; a context's client is replaced without it")
	}
	secrets, err := a.loadSecrets(ctx, f.secrets)
	if err != nil {
		return err
	}
	var dest *clientDestination
	if f.out == "" && f.certsDir == "" {
		if dest, err = a.clientDestination(ctx, named, secrets.Cluster, f.cluster); err != nil {
			return err
		}
		if dest.held != nil {
			f.name = cmp.Or(f.name, dest.held.Name)
			f.role = cmp.Or(f.role, string(dest.held.Role))
		}
	}
	if f.name == "" || f.role == "" {
		return cli.Usagef("client new needs a --name and a --role")
	}
	// Nodes refuse certificates of a retired name, and certificates issued before a cutoff that
	// lies in the future.
	now := time.Now()
	if err := sdk.IssuableName(secrets, f.name, now); err != nil {
		return err
	}
	ttl := f.ttl
	if ttl == 0 {
		ttl = clientValidity[pki.Role(f.role)]
	}
	if ttl > secrets.CutoffLifetime() {
		if err := a.raiseClientLifetime(ctx, f.secrets, ttl, secrets.CutoffLifetime()); err != nil {
			return err
		}
	}
	config, err := clientfile.New(f.name, pki.Role(f.role), secrets.ClientCA(), secrets.CABundle(), secrets.Cluster, ttl, now)
	if err != nil {
		return err
	}
	leaf, err := config.Leaf()
	if err != nil {
		return err
	}
	switch {
	case f.certsDir != "":
		return a.writeCertsDir(f, config, leaf)
	case f.out != "":
		return a.writeClientFile(f, config, leaf)
	}
	return a.writeContextClient(dest, config, leaf)
}

// writeClientFile writes the client file of --out, for handing to someone else.
func (a *app) writeClientFile(f clientNewFlags, config clientfile.Config, leaf *x509.Certificate) error {
	data, err := config.Encode()
	if err != nil {
		return err
	}
	path := f.out
	// The file contains the user's private key, so a new directory for it is accessible only to its
	// owner.
	if err := atomicfile.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if f.overwrite {
		err = atomicfile.WriteFile(path, data, 0o600)
	} else if _, statErr := os.Stat(path); statErr == nil {
		return fmt.Errorf("%s exists; pass --overwrite to replace it", path)
	} else {
		err = atomicfile.WriteNew(path, data, 0o600)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote %s for %s with the %s role; its certificate expires on %s\n", path, f.name, f.role, leaf.NotAfter.UTC().Format(time.DateOnly))
	return nil
}

// The file names in a certificate directory, as expected by containers' certs.d and skopeo's
// --dest-cert-dir.
const (
	certsDirCert = "client.cert"
	certsDirKey  = "client.key"
	certsDirCA   = "ca.crt"
)

// writeCertsDir writes the client's certificate, key and cluster CA to the directory of
// --certs-dir. The key has mode 0600, and a new directory has mode 0700. An existing key is
// replaced only with --overwrite.
func (a *app) writeCertsDir(f clientNewFlags, config clientfile.Config, leaf *x509.Certificate) error {
	dir := f.certsDir
	key := filepath.Join(dir, certsDirKey)
	if _, err := os.Stat(key); err == nil && !f.overwrite {
		return fmt.Errorf("%s exists; pass --overwrite to replace it", key)
	}
	if err := atomicfile.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, file := range []struct {
		name, data string
		perm       os.FileMode
	}{
		{certsDirKey, config.Key, 0o600},
		{certsDirCert, config.Certificate, 0o644},
		{certsDirCA, config.ClusterCA, 0o644},
	} {
		if err := atomicfile.Replace(filepath.Join(dir, file.name), []byte(file.data), file.perm); err != nil {
			return err
		}
	}
	if err := atomicfile.SyncDir(dir); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote %s, %s and %s for %s with the %s role, cluster %s; the certificate expires on %s\n",
		filepath.Join(dir, certsDirCert), certsDirKey, certsDirCA, f.name, f.role, config.Cluster, leaf.NotAfter.UTC().Format("2006-01-02 at 15:04 MST"))
	return nil
}

// raiseClientLifetime records ttl in the secrets file as the longest client lifetime. This must
// happen before the certificate is issued: cutoffs are kept, and a cluster CA rotation waits to
// finish, until every certificate within the recorded lifetime has expired.
//
// clientNew calls it only when ttl is longer than the longest lifetime the file accounts for. A
// default client can therefore be issued from a read-only secrets file. If the lifetime cannot be
// recorded, because the secrets come from standard input or the file is not writable, no client is
// issued.
func (a *app) raiseClientLifetime(ctx context.Context, sf flavor.SecretsFlags, ttl time.Duration, recorded time.Duration) error {
	path, err := a.secretsPath(ctx, sf)
	if err != nil {
		return err
	}
	if path == "-" {
		return fmt.Errorf("--ttl %v is longer than the longest client lifetime the secrets file accounts for, %v, and a secrets file from standard input can't record a longer one; run client new with a writable secrets file to raise it, or pass a shorter --ttl", ttl, recorded)
	}
	_, err = a.updateSecrets(ctx, sf, func(s *clustersecrets.Secrets) error {
		if !s.RaiseClientLifetime(ttl) {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("--ttl %v is longer than the longest client lifetime the secrets file accounts for, %v, and recording it failed: %w; run client new with a writable secrets file to raise it, or pass a shorter --ttl", ttl, recorded, err)
	}
	return nil
}
