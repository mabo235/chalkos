package chalkctl

import (
	"cmp"
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clientfile"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// contextFlag is --context, chalkctl's only global flag. It selects the context of a command.
const contextFlag = "context"

// ownContextAnnotation marks commands that handle --context themselves, such as those of the
// context group. Their --file, --cluster, --client and --secrets set the fields of a context, so
// chalkctl does not fill these flags from the context in effect.
const ownContextAnnotation = "chalkctl.ownContext"

// newContextAnnotation marks client new, whose --context may name a context that does not exist
// yet. In that case no context is selected.
const newContextAnnotation = "chalkctl.newContext"

// selection is the context in effect for a command.
type selection struct {
	cfg *contexts.Config
	// named is the value of --context. client new writes into that context.
	named string
	// name and ctx are the context in effect, or empty and nil when there is none.
	name string
	ctx  *contexts.Context
	// by is what selected the context: --context, $CHALKOSCONTEXT or current.
	by string
	// overridden is the current context when ./chalkos.yaml overrides it, because it is not one of
	// the context's cluster files.
	overridden string
}

// The values of selection.by.
const (
	byFlag    = "--context"
	byEnv     = "$" + contexts.Env
	byCurrent = "current"
)

// selectionKey is the key of the running command's selection in its context.Context.
type selectionKey struct{}

// loadContexts reads the config file with the contexts. If others can write the file, it only
// warns: they could point chalkctl at other cluster files, but the file contains no keys. It does
// not warn while the command's streams are unset, as when New adds the flavor commands or during
// completion. The command itself warns when it runs.
func (a *app) loadContexts() (*contexts.Config, error) {
	cfg, err := contexts.Load(a.configDir)
	if err != nil {
		return nil, err
	}
	if a.stderr == nil {
		return cfg, nil
	}
	if fi, err := os.Stat(cfg.Path()); err == nil && fi.Mode().Perm()&0o022 != 0 && ownFile(cfg.Path(), fi) && a.warnedFiles.first(cfg.Path()) {
		fmt.Fprintf(a.stderr, "chalkctl: warning: %s names the cluster files chalkctl reads and is writable by others (mode %04o); chmod 600 it\n", cfg.Path(), fi.Mode().Perm())
	}
	return cfg, nil
}

// inEffect returns the context in effect: that of --context, else that of $CHALKOSCONTEXT, else the
// current one. If ./chalkos.yaml exists and is not one of the current context's files, it overrides
// the current context. Selecting a context that is not in the config file is an error.
func inEffect(cfg *contexts.Config, flag string) (selection, error) {
	s := selection{cfg: cfg}
	switch env := os.Getenv(contexts.Env); {
	case flag != "":
		s.name, s.by = flag, byFlag
	case env != "":
		s.name, s.by = env, byEnv
	case cfg.Current != "":
		if x := cfg.Contexts[cfg.Current]; x.File != "" && workingFilesElsewhere(x.File) {
			s.overridden = cfg.Current
			return s, nil
		}
		s.name, s.by = cfg.Current, byCurrent
	default:
		return s, nil
	}
	x, err := cfg.Get(s.name)
	if err != nil {
		return selection{}, err
	}
	s.ctx = x
	return s, nil
}

// workingFilesElsewhere reports whether ./chalkos.yaml exists and is not part of the cluster files
// at file.
func workingFilesElsewhere(file string) bool {
	if _, err := os.Stat(fleet.DefaultFile); err != nil {
		return false
	}
	return !sameFiles(file, fleet.DefaultFile)
}

// sameFiles reports whether a and b refer to the same cluster files. They match when they are the
// same file or folder, or when one is a folder that directly contains the other. Paths are made
// absolute and symlinks are resolved first.
func sameFiles(a, b string) bool {
	ra, rb := realPath(a), realPath(b)
	return ra == rb || isDir(ra) && filepath.Dir(rb) == ra || isDir(rb) && filepath.Dir(ra) == rb
}

func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// clientCluster returns the cluster of a context's client file. It is empty when there is no such
// file or it cannot be read.
func clientCluster(cfg *contexts.Config, x *contexts.Context) string {
	if x.Client == "" {
		return ""
	}
	c, err := clientfile.Read(cfg.ClientPath(x.Client))
	if err != nil {
		return ""
	}
	return c.Cluster
}

// clusterOfContext returns the cluster a context selects: its own cluster field, or else its client
// file's cluster.
func clusterOfContext(cfg *contexts.Config, x *contexts.Context) string {
	if x.Cluster != "" {
		return x.Cluster
	}
	return clientCluster(cfg, x)
}

// lookupValue returns the flag's value, or an empty string if the command does not have the flag.
func lookupValue(f *pflag.Flag) string {
	if f == nil {
		return ""
	}
	return f.Value.String()
}

// selectContext fills the command's --file and --cluster from the context in effect before the
// command runs. It also stores the selection for choosing the credentials later. With --file,
// neither the context's files nor its cluster are used. With only --cluster, the context's files
// are still used. The config file is read only when there is a flag to fill or --context is given.
func (a *app) selectContext(cmd *cobra.Command) error {
	if cmd.Annotations[ownContextAnnotation] != "" {
		return nil
	}
	fs := cmd.Flags()
	file, cluster := fs.Lookup("file"), fs.Lookup("cluster")
	secrets, client := fs.Lookup("secrets"), fs.Lookup("client")
	named := lookupValue(fs.Lookup(contextFlag))
	fileGiven := file != nil && file.Value.String() != ""
	fill := file != nil && !fileGiven ||
		cluster != nil && cluster.Value.String() == "" && !fileGiven ||
		(secrets != nil || client != nil) && lookupValue(secrets) == "" && lookupValue(client) == ""
	if !fill && named == "" {
		return nil
	}
	cfg, err := a.loadContexts()
	if err != nil {
		return err
	}
	effective := named
	if cmd.Annotations[newContextAnnotation] != "" && cfg.Contexts[named] == nil {
		effective = ""
	}
	s, err := inEffect(cfg, effective)
	if err != nil {
		return err
	}
	s.named = named
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	cmd.SetContext(context.WithValue(ctx, selectionKey{}, &s))
	if s.ctx == nil {
		return nil
	}
	if file != nil && !fileGiven && s.ctx.File != "" {
		if err := file.Value.Set(s.ctx.File); err != nil {
			return err
		}
	}
	if cluster == nil || cluster.Value.String() != "" || fileGiven {
		return nil
	}
	// A cluster name only makes sense with cluster files. Without any, the context's cluster is
	// used only for choosing the credentials.
	if file != nil && lookupValue(file) == "" {
		if _, err := os.Stat(fleet.DefaultFile); err != nil {
			return nil
		}
	}
	if name := clusterOfContext(cfg, s.ctx); name != "" {
		return cluster.Value.Set(name)
	}
	return nil
}

// applyContext does for fs, a flag set parsed outside cobra, what chalkctl does before a normal
// command runs. It fills the cluster files and the cluster from the named context, or else from the
// one in effect. If neither --client nor --secrets was given, it also fills in the credentials
// picked by chooseCredentials.
func (a *app) applyContext(ctx context.Context, fs *pflag.FlagSet, named string) error {
	cmd := &cobra.Command{}
	cmd.Flags().AddFlagSet(fs)
	cmd.Flags().String(contextFlag, named, "")
	cmd.SetContext(ctx)
	if err := a.selectContext(cmd); err != nil {
		return err
	}
	return a.chooseCredentials(cmd.Context(), cmd)
}

// completeInContext wraps complete so that the context in effect fills cmd's flags first. This is
// needed because completion runs no pre-run hooks. If the context cannot be selected, nothing is
// completed.
func (a *app) completeInContext(complete cobra.CompletionFunc) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if err := a.selectContext(cmd); err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return complete(cmd, args, toComplete)
	}
}

// selectionOf returns the selection that selectContext stored for the command. If selectContext had
// no flags to fill and stored none, it returns the selection in effect now.
func (a *app) selectionOf(ctx context.Context, cmd *cobra.Command) (selection, error) {
	if s, ok := ctx.Value(selectionKey{}).(*selection); ok {
		return *s, nil
	}
	cfg, err := a.loadContexts()
	if err != nil {
		return selection{}, err
	}
	return inEffect(cfg, lookupValue(cmd.Flags().Lookup(contextFlag)))
}

// contextNamed returns the running command's --context, or an empty string.
func contextNamed(ctx context.Context) string {
	if s, ok := ctx.Value(selectionKey{}).(*selection); ok {
		return s.named
	}
	return ""
}

// credentialKind is the kind of credentials a command takes from a context.
type credentialKind int

const (
	// secretsOnly is for a command that needs the secrets file.
	secretsOnly credentialKind = iota
	// clientOrSecrets is for a command that can also run with a client file.
	clientOrSecrets
	// clientOnly is for reading registries with a client file. It never reads a secrets file.
	clientOnly
)

// contextCredentials returns the credentials a command takes from the contexts, or an empty path
// for none. The path is for --client when client is true, and for --secrets otherwise. f gives the
// cluster files, and chosen is the cluster in them the command runs on. chosen is empty without
// cluster files.
//
//  1. The context in effect is used if its cluster is the command's. A command that can run with a
//     client takes the context's client, or else its secrets. Other commands take its secrets.
//  2. Otherwise, a command that can run with a client uses the one context with the same cluster
//     files and cluster. Several such contexts are an error.
//
// The client is preferred so that no secrets file is decrypted unnecessarily.
func (a *app) contextCredentials(s selection, f flavor.ClusterFlags, chosen string, kind credentialKind) (name, path string, client bool, err error) {
	of := func(x *contexts.Context) (string, bool) {
		switch {
		case x.Client != "" && kind != secretsOnly:
			return s.cfg.ClientPath(x.Client), true
		case x.Secrets != "" && kind != clientOnly:
			return x.Secrets, false
		}
		return "", false
	}
	if s.ctx != nil {
		if c := clusterOfContext(s.cfg, s.ctx); chosen == "" || c == "" || c == chosen {
			if path, client := of(s.ctx); path != "" {
				return s.name, path, client, nil
			}
		}
	}
	files := f.File
	if files == "" {
		if _, err := os.Stat(fleet.DefaultFile); err == nil {
			files = fleet.DefaultFile
		}
	}
	if kind == secretsOnly || chosen == "" || files == "" || s.cfg == nil {
		return "", "", false, nil
	}
	var found []string
	for _, name := range s.cfg.Names() {
		x := s.cfg.Contexts[name]
		file := x.File
		if file == "" {
			file = fleet.DefaultFile
		}
		if p, _ := of(x); p == "" || clusterOfContext(s.cfg, x) != chosen || !sameFiles(file, files) {
			continue
		}
		found = append(found, name)
	}
	switch len(found) {
	case 0:
		return "", "", false, nil
	case 1:
		path, client := of(s.cfg.Contexts[found[0]])
		return found[0], path, client, nil
	}
	return "", "", false, fmt.Errorf("contexts %s all hold credentials of cluster %s; pass --context", strs.And(found), chosen)
}

// clusterFlagsOf returns the values of cmd's --file and --cluster after selectContext has filled
// them.
func clusterFlagsOf(cmd *cobra.Command) flavor.ClusterFlags {
	fs := cmd.Flags()
	return flavor.ClusterFlags{File: lookupValue(fs.Lookup("file")), Cluster: lookupValue(fs.Lookup("cluster"))}
}

// chooseCredentials picks the credentials for a command that takes a secrets file or a client file
// and was given neither. It takes those of the contexts, see contextCredentials, or else the
// secrets file in the Cluster document. The secrets file comes last because it contains every key
// of the cluster.
//
// It runs once before cmd and sets --client or --secrets, so every part of the command uses the
// same credentials. It returns an error when the Cluster's secrets are of a kind chalkctl does not
// read.
func (a *app) chooseCredentials(ctx context.Context, cmd *cobra.Command) error {
	secrets, client := cmd.Flags().Lookup("secrets"), cmd.Flags().Lookup("client")
	if secrets == nil && client == nil || lookupValue(secrets) != "" || lookupValue(client) != "" {
		return nil
	}
	f := clusterFlagsOf(cmd)
	// Ignore the error: the command reads the cluster files and chooses the cluster again, and
	// reports it then.
	var c *fleet.Cluster
	if cmd.Flags().Lookup("file") != nil {
		c, _ = a.chosenCluster(ctx, f)
	}
	chosen := f.Cluster
	if c != nil {
		chosen = c.Name()
	}
	s, err := a.selectionOf(ctx, cmd)
	if err != nil {
		return err
	}
	kind := secretsOnly
	if client != nil {
		kind = clientOrSecrets
	}
	name, path, isClient, err := a.contextCredentials(s, f, chosen, kind)
	switch {
	case err != nil:
		return err
	case path != "" && isClient:
		a.clientContext = name
		if x := s.cfg.Contexts[name]; x != nil {
			a.clientContextSecrets = x.Secrets
		}
		return client.Value.Set(path)
	case path != "" && secrets != nil:
		return secrets.Value.Set(path)
	case secrets == nil || c == nil:
		return nil
	}
	path, err = clusterSecretsPath(c)
	if err != nil || path == "" {
		return err
	}
	return secrets.Value.Set(path)
}

// scanContext fills the cluster files and cluster of a scanned command line from the context in
// effect, as selectContext does for a command's flags. chalkctl needs them to add the flavor
// commands before the command runs. An unreadable config file is ignored here, because the command
// reports it when it runs.
func (a *app) scanContext(s *scanned) {
	cfg, err := a.loadContexts()
	if err != nil {
		return
	}
	sel, err := inEffect(cfg, s.context)
	if err != nil || sel.ctx == nil || s.file != "" {
		return
	}
	s.file = sel.ctx.File
	if s.cluster == "" {
		s.cluster = clusterOfContext(cfg, sel.ctx)
	}
}

// clientDestination is the context that client new writes a client into.
type clientDestination struct {
	cfg  *contexts.Config
	name string
	// ctx is the existing context, or nil for a new one, which gets files and cluster.
	ctx            *contexts.Context
	files, cluster string
	// held is the context's present client, which a reissue replaces. It is nil if there is none.
	held *clientfile.Config
}

// clientDestination returns the context that client new writes a client of the cluster into. This
// is the context of --context, or else the context in effect if it has the same cluster, or else
// the context named after the cluster. A context of another cluster is refused. A new context gets
// the command's cluster files.
func (a *app) clientDestination(ctx context.Context, named, cluster string, f flavor.ClusterFlags) (*clientDestination, error) {
	s, ok := ctx.Value(selectionKey{}).(*selection)
	if !ok {
		cfg, err := a.loadContexts()
		if err != nil {
			return nil, err
		}
		sel, err := inEffect(cfg, "")
		if err != nil {
			return nil, err
		}
		s = &sel
	}
	d := &clientDestination{cfg: s.cfg, cluster: cluster}
	switch {
	case named != "":
		d.name = named
	case s.ctx != nil && clusterOfContext(s.cfg, s.ctx) == cluster:
		d.name = s.name
	default:
		d.name = cluster
	}
	if err := contexts.ValidName(d.name); err != nil {
		return nil, cli.Usagef("%v; name the context with --context", err)
	}
	if x := s.cfg.Contexts[d.name]; x != nil {
		if c := clusterOfContext(s.cfg, x); c != "" && c != cluster {
			return nil, fmt.Errorf("context %s is of cluster %s, not %s; pass --context with another name", d.name, c, cluster)
		}
		d.ctx = x
		if x.Client != "" {
			if held, err := clientfile.Read(s.cfg.ClientPath(x.Client)); err == nil {
				d.held = &held
			}
		}
		return d, nil
	}
	files := f.File
	if files == "" {
		if _, err := os.Stat(fleet.DefaultFile); err == nil {
			files = fleet.DefaultFile
		}
	}
	if files != "" {
		abs, err := filepath.Abs(files)
		if err != nil {
			return nil, err
		}
		d.files = abs
	}
	return d, nil
}

// writeContextClient saves the client in the context of d, creating the context if it is new. An
// existing client file is replaced atomically.
func (a *app) writeContextClient(d *clientDestination, config clientfile.Config, leaf *x509.Certificate) error {
	data, err := config.Encode()
	if err != nil {
		return err
	}
	first := len(d.cfg.Contexts) == 0
	rel, err := d.cfg.WriteClient(d.name, data)
	if err != nil {
		return err
	}
	x := contexts.Context{File: d.files, Cluster: d.cluster}
	if d.ctx != nil {
		x = *d.ctx
		x.Cluster = cmp.Or(x.Cluster, d.cluster)
	}
	x.Client = rel
	if err := d.cfg.Set(d.name, x); err != nil {
		return err
	}
	if err := d.cfg.Save(); err != nil {
		return err
	}
	msg := fmt.Sprintf("context %s: client %s with the %s role, expires on %s", d.name, config.Name, config.Role, leaf.NotAfter.UTC().Format(time.DateOnly))
	if d.held != nil {
		if old, err := d.held.Leaf(); err == nil {
			verb := "expires"
			if !time.Now().Before(old.NotAfter) {
				verb = "expired"
			}
			msg += fmt.Sprintf(" (replaced one that %s on %s)", verb, old.NotAfter.UTC().Format(time.DateOnly))
		}
	}
	if first {
		msg += "; " + d.name + " is the current context"
	}
	fmt.Fprintln(a.stdout, msg)
	return nil
}

// contextReissues returns the client new command lines to run after a CA rotation has finished.
// There is one for each context of the cluster whose client was not issued by the cluster CA ca
// (PEM).
func (a *app) contextReissues(cluster, ca string) []string {
	cfg, err := contexts.Load(a.configDir)
	if err != nil {
		return nil
	}
	roots, err := pki.BundlePool(ca)
	if err != nil {
		return nil
	}
	var lines []string
	for _, name := range cfg.Names() {
		x := cfg.Contexts[name]
		if x.Client == "" || clusterOfContext(cfg, x) != cluster {
			continue
		}
		c, err := clientfile.Read(cfg.ClientPath(x.Client))
		if err != nil {
			continue
		}
		leaf, err := c.Leaf()
		if err != nil {
			continue
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, CurrentTime: leaf.NotBefore}); err != nil {
			lines = append(lines, "chalkctl client new --context "+name)
		}
	}
	return lines
}
