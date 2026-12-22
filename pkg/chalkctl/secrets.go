package chalkctl

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	"filippo.io/age/plugin"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
)

// loadSecrets reads the secrets file in any supported format. It reads age identities only if the
// file is encrypted.
func (a *app) loadSecrets(ctx context.Context, s flavor.SecretsFlags) (clustersecrets.Secrets, error) {
	path, err := a.secretsPath(ctx, s)
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	source, err := clusterSecretsSource(path)
	if err != nil {
		return clustersecrets.Secrets{}, err
	}
	if path == "-" {
		_, plain, err := sourcesIn(ctx).stdin(a.stdin, a.identities(ctx, s))
		if err != nil {
			return clustersecrets.Secrets{}, fmt.Errorf("read the secrets file: %w", err)
		}
		secrets, err := a.decodeSecrets(ctx, s, path, plain)
		if err != nil {
			return clustersecrets.Secrets{}, err
		}
		return secrets, a.checkSecretsCluster(ctx, s, secrets)
	}
	sources := sourcesIn(ctx)
	if sources == nil {
		sources = &secretSources{ctx: ctx, app: a, identities: s.Identities}
	}
	secrets, err := sources.bundle(source)
	if v, ok := errors.AsType[*clustersecrets.VersionError](err); ok {
		return clustersecrets.Secrets{}, versionError(source.path, v)
	}
	if err != nil {
		return clustersecrets.Secrets{}, fmt.Errorf("read the secrets file %s: %w", source.path, err)
	}
	return secrets, a.checkSecretsCluster(ctx, s, secrets)
}

// checkSecretsCluster refuses secrets that belong to a different cluster from the one the command
// runs on. That is the cluster from --cluster, or else the only Cluster in the cluster files. If
// neither exists, the command uses the cluster of the secrets. If the cluster files do not
// determine one, the error is reported where they are read.
func (a *app) checkSecretsCluster(ctx context.Context, s flavor.SecretsFlags, secrets clustersecrets.Secrets) error {
	if s.Cluster == nil {
		return nil
	}
	name := s.Cluster.Cluster
	// Ignore a usage error here and use the name from --cluster. The error occurs if the cluster
	// files have several Clusters and none was selected, or if --cluster is given without cluster
	// files.
	switch c, err := a.chosenCluster(ctx, *s.Cluster); {
	case errors.Is(err, cli.ErrUsage):
	case err != nil:
		return err
	case c != nil:
		name = c.Name()
	}
	if name == "" {
		return nil
	}
	return secrets.CheckCluster(name)
}

// decodeSecrets decodes data, the contents of the secrets file at path. If it is encrypted, it is
// decrypted with the age identities from s.
func (a *app) decodeSecrets(ctx context.Context, s flavor.SecretsFlags, path string, data []byte) (clustersecrets.Secrets, error) {
	secrets, err := clustersecrets.Read(data, a.identities(ctx, s))
	if v, ok := errors.AsType[*clustersecrets.VersionError](err); ok {
		return clustersecrets.Secrets{}, versionError(path, v)
	}
	if err != nil {
		return clustersecrets.Secrets{}, fmt.Errorf("%s: %w", path, err)
	}
	return secrets, nil
}

// versionError reports that the secrets file at path has a version chalkctl cannot read. Such a
// file is never converted. The user has to generate new secrets.
func versionError(path string, v *clustersecrets.VersionError) error {
	return fmt.Errorf("%s is version %d; chalkos reads version %d only, so generate new secrets with chalkctl gen secrets --cluster <name>", filepath.Base(path), v.Got, clustersecrets.Version)
}

// identities returns a function that reads the age identities from s, needed only for an encrypted
// secrets file.
func (a *app) identities(ctx context.Context, s flavor.SecretsFlags) func() ([]age.Identity, error) {
	parse := func() ([]age.Identity, error) { return a.ageIdentities(ctx, s.Identities) }
	c := a.identityParses
	if c == nil {
		return parse
	}
	key := strings.Join(s.Identities, "\x00")
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.parsed[key]; !ok {
		c.parsed[key] = sync.OnceValues(func() ([]age.Identity, error) {
			c.mu.Lock()
			c.parses++
			c.mu.Unlock()
			return parse()
		})
	}
	return c.parsed[key]
}

// identityCache caches the age identities a command parsed, keyed by the identity files. parses
// counts the parses, for the tests.
type identityCache struct {
	mu     sync.Mutex
	parsed map[string]func() ([]age.Identity, error)
	parses int
}

// secretsPath returns the secrets file from --secrets, where - means standard input. Without the
// flag it returns the spec.secrets.file.path of the Cluster the command runs on. chalkctl never
// searches for a secrets file. The file contains every key of the cluster, so it is read only if
// the user specified it.
func (a *app) secretsPath(ctx context.Context, s flavor.SecretsFlags) (string, error) {
	if s.Path != "" {
		return s.Path, nil
	}
	if s.Cluster != nil {
		c, err := a.chosenCluster(ctx, *s.Cluster)
		if err != nil {
			return "", err
		}
		if c != nil {
			path, err := clusterSecretsPath(c)
			if err != nil || path != "" {
				return path, err
			}
		}
	}
	return "", errors.New("pass the secrets file with --secrets FILE, or --secrets - to read it from standard input, or name it in the Cluster's spec.secrets.file.path")
}

// ageIdentities parses the given identity files, which must all load. If none are given, it looks
// for identities in the places where SOPS does.
func (a *app) ageIdentities(ctx context.Context, files []string) ([]age.Identity, error) {
	return agefile.Lookup{
		UI:         a.pluginUI(),
		Passphrase: a.passphrase,
		Warn:       func(err error) { fmt.Fprintf(a.stderr, "chalkctl: warning: skipping %v\n", err) },
		Opened:     func(file string) { a.warnReadable(file, "a private key") },
		Legacy:     func(w string) { fmt.Fprintf(a.stderr, "chalkctl: warning: %s\n", w) },
	}.Identities(ctx, files)
}

func (a *app) pluginUI() *plugin.ClientUI {
	return plugin.NewTerminalUI(func(format string, v ...any) {
		fmt.Fprintf(a.stderr, "chalkctl: "+format+"\n", v...)
	}, func(format string, v ...any) {
		fmt.Fprintf(a.stderr, "chalkctl: warning: "+format+"\n", v...)
	})
}

// passphrase asks for an SSH key's passphrase on the terminal.
func (a *app) passphrase(ctx context.Context, file string) agefile.SSHPassphrase {
	return func() ([]byte, error) {
		pass, err := a.readSecret(ctx, fmt.Sprintf("Passphrase for %s: ", file))
		if errors.Is(err, errNoTerminal) {
			return nil, fmt.Errorf("%s is encrypted and there is no terminal to ask for its passphrase", file)
		}
		return pass, err
	}
}

var (
	errNoTerminal  = errors.New("there is no terminal")
	errInterrupted = errors.New("interrupted")
)

// ttySecret asks for a secret on the terminal without echoing it.
func ttySecret(ctx context.Context, prompt string) ([]byte, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, errNoTerminal
	}
	defer tty.Close()
	fd := int(tty.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return nil, errNoTerminal
	}
	fmt.Fprint(tty, prompt)
	secret, err := readInterruptible(ctx, func() ([]byte, error) { return term.ReadPassword(fd) }, func() { term.Restore(fd, state) })
	fmt.Fprintln(tty)
	return secret, err
}

// readInterruptible returns the result of read, or errInterrupted once ctx ends. chalkctl handles
// SIGINT itself, so Ctrl-C does not end term.ReadPassword, which cannot be cancelled. The read is
// therefore abandoned, and restore turns echo back on.
func readInterruptible(ctx context.Context, read func() ([]byte, error), restore func()) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := read()
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		restore()
		return nil, errInterrupted
	}
}

type recoveryKeyFlags struct {
	cluster flavor.ClusterFlags
	secrets flavor.SecretsFlags
}

func (a *app) recoveryKeyCommand() *cobra.Command {
	var f recoveryKeyFlags
	cmd := a.command(&cobra.Command{
		Use:         "recovery-key <node>",
		Short:       "Print a node's recovery key",
		Long:        recoveryKeyLong,
		Example:     recoveryKeyExample,
		Args:        cli.ExactArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.recoveryKey(ctx, f, pos) })
	f.cluster.Register(cmd.Flags())
	f.secrets.Cluster = &f.cluster
	f.secrets.Register(cmd.Flags())
	return cmd
}

func (a *app) recoveryKey(ctx context.Context, f recoveryKeyFlags, pos []string) error {
	c, err := a.loadCluster(ctx, f.cluster, pos[0])
	if err != nil {
		return err
	}
	if err := c.RequireNodes("recovery-key"); err != nil {
		return err
	}
	if err := c.Node(pos[0]); err != nil {
		return err
	}
	secrets, err := a.loadSecrets(ctx, f.secrets)
	if err != nil {
		return err
	}
	key, err := clustersecrets.RecoveryKey(secrets.RecoverySecret, pos[0])
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, key)
	return nil
}

type genSecretsFlags struct {
	cluster        flavor.ClusterFlags
	flavor         string
	recipients     []string
	plaintext      bool
	out, publicOut string
}

func (a *app) genSecretsCommand() *cobra.Command {
	var f genSecretsFlags
	cmd := a.command(&cobra.Command{
		Use:         "secrets",
		Short:       "Generate a cluster's secrets file",
		Long:        genSecretsLong,
		Example:     genSecretsExample,
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: flavor.NoCredentials}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.genSecrets(ctx, f) })
	fs := cmd.Flags()
	fs.StringVarP(&f.cluster.File, "file", "f", "", "cluster file, or a folder whose *.yaml and *.yml files are read in name order, without its subfolders, whose Cluster of the name gives the flavor and the materials its images declare (default the context's file, else "+fleet.DefaultFile+" in the current directory, when it exists)")
	fs.StringVarP(&f.cluster.Cluster, "cluster", "c", "", "cluster the secrets are of, which names the files (default the context's cluster unless --file is given, else the cluster files' only Cluster)")
	fs.StringVar(&f.flavor, "flavor", "", "the cluster's flavor (default the Cluster's in the cluster files, else none)")
	fs.StringArrayVar(&f.recipients, "recipient", nil, "age recipient to encrypt <cluster>.age to: a post-quantum age public key (age1pq1…) or an age plugin recipient; may be repeated")
	fs.BoolVar(&f.plaintext, "plaintext", false, "write <cluster>.json unencrypted, for files protected by other means")
	fs.StringVar(&f.out, "out", ".", "directory to write the files to, or - to write the secrets file alone to standard output")
	fs.StringVar(&f.publicOut, "public-out", "", "new file to write the public half to (default <cluster>.pub.json in --out; required with --out -)")
	return cmd
}

func (a *app) genSecrets(ctx context.Context, f genSecretsFlags) error {
	recipients := f.recipients
	docs, err := a.loadDocuments(ctx, flavor.ClusterFlags{File: f.cluster.File})
	if err != nil {
		return err
	}
	if f.cluster.Cluster == "" && docs != nil {
		if names := docs.ClusterNames(); len(names) == 1 {
			f.cluster.Cluster = names[0]
		}
	}
	if f.cluster.Cluster == "" {
		return cli.Usagef("gen secrets needs --cluster or a context, the cluster the secrets are of")
	}
	if (len(recipients) == 0) == !f.plaintext {
		return cli.Usagef("pass --recipient (one or more) or --plaintext")
	}
	if f.out == "-" {
		if f.publicOut == "" {
			return cli.Usagef("gen secrets --out - needs --public-out, the file the public half goes to")
		}
		if err := publicDirExists(f.publicOut); err != nil {
			return err
		}
		return a.genSecretsToStdout(ctx, f, recipients)
	}
	cluster := f.cluster.Cluster
	name := cluster + ".age"
	if f.plaintext {
		name = cluster + ".json"
	}
	secretsFile := filepath.Join(f.out, name)
	publicPath := f.publicOut
	if publicPath == "" {
		publicPath = filepath.Join(f.out, cluster+".pub.json")
	}
	// Never overwrite an existing secrets file: new secrets would orphan every installed node.
	for _, p := range []string{filepath.Join(f.out, cluster+".age"), filepath.Join(f.out, cluster+".json"), publicPath} {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%s exists; the secrets are generated once per cluster", p)
		}
	}
	if err := publicDirExists(publicPath); err != nil {
		return err
	}

	secrets, data, public, err := a.newSecrets(ctx, f, a.stdout, recipients)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteNew(secretsFile, data, 0o600); err != nil {
		return err
	}
	if !f.plaintext {
		a.sayRecipients(secretsFile, recipients)
	}
	if err := atomicfile.WriteNew(publicPath, public, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "wrote %s: %s\n", secretsFile, describeSecrets(secrets))
	fmt.Fprintf(a.stdout, "wrote %s\n", publicPath)
	if f.plaintext {
		fmt.Fprintf(a.stderr, "warning: %s holds the cluster's secrets unencrypted; protect it by other means, for example keep it out of version control with a .gitignore entry\n", secretsFile)
	}
	return nil
}

// describeSecrets returns the cluster of the secrets and its cluster CA, for the output of gen
// secrets. The CA is shown by its subject and the start of its fingerprint.
func describeSecrets(s clustersecrets.Secrets) string {
	ca, err := pki.ParseCertificate([]byte(s.CA.Current.Certificate))
	if err != nil {
		return "cluster " + s.Cluster
	}
	return fmt.Sprintf("cluster %s, cluster CA %s (sha256:%s…)", s.Cluster, ca.Subject.CommonName, pki.Fingerprint(ca.Raw)[:8])
}

// publicDirExists refuses a --public-out whose directory does not exist. It is called before any
// secret is generated, so that secrets are never output without their public half.
func publicDirExists(path string) error {
	dir := filepath.Dir(path)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("the directory %s of %s does not exist", dir, path)
	}
	return nil
}

// genSecretsToStdout writes new secrets to standard output, for storage in a secret manager. The
// public half goes to a new file and messages go to standard error. The public half is written
// first and removed again if the secrets cannot be written. It therefore never belongs to secrets
// that were lost.
func (a *app) genSecretsToStdout(ctx context.Context, f genSecretsFlags, recipients []string) error {
	secrets, data, public, err := a.newSecrets(ctx, f, a.stderr, recipients)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteNew(f.publicOut, public, 0o644); err != nil {
		return err
	}
	if _, err := a.stdout.Write(data); err != nil {
		os.Remove(f.publicOut)
		return err
	}
	if f.plaintext {
		fmt.Fprintln(a.stderr, "warning: the secrets went to standard output unencrypted; protect them by other means")
	} else {
		fmt.Fprintf(a.stderr, "encrypted the secrets to %s\n", strings.Join(recipients, ", "))
	}
	fmt.Fprintf(a.stderr, "wrote the secrets: %s\n", describeSecrets(secrets))
	fmt.Fprintf(a.stderr, "wrote %s\n", f.publicOut)
	return nil
}

// newSecrets generates the secrets of the cluster in f. It returns them, their encoding as a
// secrets file, and their public half. The file is encrypted to the recipients and records them,
// unless f asks for plaintext.
//
// If the cluster files contain the Cluster, the secrets get its flavor and the materials declared
// by those of its images that are already built. Progress messages go to out.
func (a *app) newSecrets(ctx context.Context, f genSecretsFlags, out io.Writer, recipients []string) (secrets clustersecrets.Secrets, data, public []byte, err error) {
	var fc *fleet.Cluster
	// Load without --cluster, because the cluster files need not contain that cluster.
	docs, err := a.loadDocuments(ctx, flavor.ClusterFlags{File: f.cluster.File})
	if err != nil {
		return secrets, nil, nil, err
	}
	if docs != nil && slices.Contains(docs.ClusterNames(), f.cluster.Cluster) {
		if fc, err = docs.Cluster(f.cluster.Cluster); err != nil {
			return secrets, nil, nil, err
		}
	}
	flavorName := f.flavor
	if fc != nil {
		if flavorName != "" && flavorName != fc.Spec.Flavor {
			return secrets, nil, nil, fmt.Errorf("--flavor %s, but the Cluster %s is of %s", flavorName, fc.Name(), cmp.Or(fc.Spec.Flavor, "no flavor"))
		}
		flavorName = fc.Spec.Flavor
	}
	secrets, err = clustersecrets.Generate(f.cluster.Cluster, flavorName, time.Now())
	if err != nil {
		return secrets, nil, nil, err
	}
	// This is the first write of the file.
	secrets.StoreVersion = 1
	if fc == nil {
		fmt.Fprintf(out, "the cluster files hold no Cluster %s; chalkctl secrets sync adds the materials its images declare\n", f.cluster.Cluster)
	} else {
		d, unread, err := deliver.ClusterDeclarations(fc, true)
		if err != nil {
			return secrets, nil, nil, err
		}
		changes, err := secrets.Sync(d, time.Now())
		if err != nil {
			return secrets, nil, nil, err
		}
		printChanges(out, secrets.Cluster, changes)
		if unread != nil {
			fmt.Fprintln(out, syncNote(*unread))
		}
	}
	if data, err = a.encodeSecrets(secrets, recipients, f.plaintext); err != nil {
		return secrets, nil, nil, err
	}
	public, err = encodePublic(secrets)
	return secrets, data, public, err
}

// encodeSecrets encodes the secrets as a secrets file. Unless plaintext is set, the file is
// encrypted to the recipients and records them.
func (a *app) encodeSecrets(secrets clustersecrets.Secrets, recipients []string, plaintext bool) ([]byte, error) {
	if plaintext {
		return secrets.Encode()
	}
	parsed, err := a.ageRecipients(recipients)
	if err != nil {
		return nil, err
	}
	secrets.Recipients = recipients
	return secrets.Encrypt(parsed...)
}

// sayRecipients prints the recipients a secrets file was encrypted to, so that an operator notices
// one that does not belong.
func (a *app) sayRecipients(path string, recipients []string) {
	fmt.Fprintf(a.stdout, "encrypted %s to %s\n", path, strings.Join(recipients, ", "))
}

func encodePublic(secrets clustersecrets.Secrets) ([]byte, error) {
	data, err := json.MarshalIndent(secrets.Public(), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// changeFlags are the flags shared by the commands that change the secrets file.
type changeFlags struct {
	out, publicOut string
	recipients     []string
}

func (c *changeFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&c.out, "out", "", "new file to write the changed secrets file to, instead of updating the secrets file in place")
	fs.StringVar(&c.publicOut, "public-out", "", "new file to write the public half to, instead of updating <cluster>.pub.json beside the secrets file in place")
	fs.StringArrayVar(&c.recipients, "recipient", nil, "age recipient to encrypt the changed secrets file to instead of those it records; may be repeated. A plaintext secrets file is encrypted only to a new .age file given with --out")
}

// secretsFile is a secrets file that a command changes, together with where and how the changes are
// written.
//
// Changes go to new files or back to the same file. When written back, the previous version is kept
// as <file>.prev. While a rotation runs, that stays the version from before the rotation.
//
// The file keeps its format, except that --out with a .age file and --recipient encrypts a plaintext
// one. An encrypted file is encrypted to the recipients it records, unless --recipient is given.
type secretsFile struct {
	secrets clustersecrets.Secrets
	// path is the file the secrets were read from. out is the file they are written to.
	path, out string
	// publicOut is the file for the public half. If empty, the public half is not written.
	publicOut  string
	format     clustersecrets.Format
	recipients []string
	sops       *sopsSecretsFile
	// outNew and publicNew are set while out and publicOut are new files that have not been written
	// yet. Later writes replace the files in place.
	outNew, publicNew bool
	// file has the lock of the secrets file until Close. It is nil for standard input and for a
	// file read without its lock.
	file *clustersecrets.File
	// perWrite is set for a rotation that changes the file in place. The file is then locked only
	// during each write. Each write reads it again with flags, the flags it was first read with.
	perWrite bool
	flags    flavor.SecretsFlags
	// recipientsGiven is set if --recipient was used. Otherwise a file that is read again is
	// encrypted to the recipients it records at that time.
	recipientsGiven bool
	// read is the file's contents as chalkctl last read or wrote them, and decoded is the secrets
	// in them. If the same bytes are read again, they need no decryption. decrypts counts the
	// decryptions, for the tests.
	read     []byte
	decoded  clustersecrets.Secrets
	decrypts int
	// duringRotation is set after a write that replaced a file with a recorded rotation. The
	// previous version of the file is then still the one from before the rotation.
	duringRotation bool
}

// Close releases the secrets file's lock.
func (f *secretsFile) Close() error {
	if f.file == nil {
		return nil
	}
	return f.file.Close()
}

// inPlace reports whether the changes are written back to the file they were read from.
func (f *secretsFile) inPlace() bool { return f.out == f.path }

// openSecrets reads the secrets file for a command that changes it. It decides where and how to
// write the changes before anything is changed.
//
// The recipients come from inside the encrypted file or from --recipient. They never come from the
// public half, because anyone who can write to the directory of the secrets file could change that.
func (a *app) openSecrets(ctx context.Context, s flavor.SecretsFlags, change changeFlags) (*secretsFile, error) {
	return a.openSecretsFile(ctx, s, change, true)
}

// openSecretsPerWrite is openSecrets for a rotation. A file changed in place is read without its
// lock, which is safe because every write replaces the file atomically. Rotations of other clusters
// can then write between this one's saves. Each save takes the lock. A command that changes nothing
// never does, so it also works with a file it cannot write, such as one in the Nix store.
//
// A file written elsewhere with --out, including one read from standard input, stays locked for the
// whole command as with openSecrets.
func (a *app) openSecretsPerWrite(ctx context.Context, s flavor.SecretsFlags, change changeFlags) (*secretsFile, error) {
	f, err := a.openSecretsFile(ctx, s, change, change.out != "")
	if err != nil || f.file != nil || !f.inPlace() {
		return f, err
	}
	f.perWrite, f.flags = true, s
	return f, nil
}

// secretsWait returns how chalkctl waits for the lock of the secrets file at path. It prints one
// message, and Ctrl-C ends the wait.
func (a *app) secretsWait(ctx context.Context, path string) clustersecrets.Wait {
	return clustersecrets.Wait{Ctx: ctx, Waiting: func() {
		fmt.Fprintf(a.stdout, "waiting for another command that changes %s\n", path)
	}}
}

// openSecretsFile is openSecrets with a choice about the lock. If lock is false, the file is read
// without taking its lock, and the returned secretsFile does not have it.
func (a *app) openSecretsFile(ctx context.Context, s flavor.SecretsFlags, change changeFlags, lock bool) (*secretsFile, error) {
	path, err := a.secretsPath(ctx, s)
	if err != nil {
		return nil, err
	}
	if path == "-" && change.out == "" {
		return nil, errors.New("the secrets file from standard input cannot be updated in place; pass --out")
	}
	if path == "-" {
		// Standard input can be read only once, so share it with the other code of this command
		// that loads the secrets file.
		data, plain, err := sourcesIn(ctx).stdin(a.stdin, a.identities(ctx, s))
		if err != nil {
			return nil, fmt.Errorf("read the secrets file: %w", err)
		}
		return a.readSecretsFile(ctx, s, path, data, plain, change)
	}
	source, err := clusterSecretsSource(path)
	if err != nil {
		return nil, err
	}
	if source.provider == "sops" && (change.out != "" || len(change.recipients) != 0) {
		return nil, errors.New("rotation updates SOPS files in place using their existing keys; omit --out and --recipient")
	}
	path = source.path
	// Lock the file with --out too. Otherwise a second command could read a rotation's state while
	// the first one advances it, and act on the nodes with the old state. If the file is locked,
	// for example during a rotation's write, wait for it.
	var file *clustersecrets.File
	var data []byte
	if lock {
		file, data, err = clustersecrets.OpenWait(a.secretsWait(ctx, path), path)
	} else if data, err = os.ReadFile(path); err != nil {
		err = fmt.Errorf("read the secrets file: %w", err)
	}
	if err != nil {
		return nil, err
	}
	if source.provider == "sops" {
		f, err := readSOPSSecretsFile(ctx, a.stderr, path, data, change)
		if err != nil {
			file.Close()
			return nil, err
		}
		f.file = file
		return f, nil
	}
	format, err := clustersecrets.DetectFormat(data)
	if err != nil || (source.provider == "file") != (format == clustersecrets.FormatJSON) {
		file.Close()
		return nil, fmt.Errorf("%s: expected a %s secrets file", path, source.provider)
	}
	f, err := a.readSecretsFile(ctx, s, path, data, data, change)
	if err != nil {
		file.Close()
		return nil, err
	}
	f.file = file
	return f, nil
}

// readSecretsFile does the part of openSecrets that follows reading the file. data is the file as
// read and determines its format. plain is data or its decrypted form, and contains the secrets.
func (a *app) readSecretsFile(ctx context.Context, s flavor.SecretsFlags, path string, data, plain []byte, c changeFlags) (*secretsFile, error) {
	format, err := clustersecrets.DetectFormat(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	secrets, err := a.decodeSecrets(ctx, s, path, plain)
	if err != nil {
		return nil, err
	}
	if err := a.checkSecretsCluster(ctx, s, secrets); err != nil {
		return nil, err
	}
	f := &secretsFile{secrets: secrets, path: path, out: path, format: format, recipients: secrets.Recipients}
	if err := f.configurePublic(c); err != nil {
		return nil, err
	}
	if c.out != "" {
		f.out, f.outNew = c.out, true
		if err := mustNotExist(c.out); err != nil {
			return nil, err
		}
	}
	toAge := strings.HasSuffix(c.out, ".age")
	if format == clustersecrets.FormatJSON {
		switch {
		case len(c.recipients) > 0 && !toAge:
			return nil, fmt.Errorf("%s is plaintext; --recipient encrypts it only to a new .age file given with --out", path)
		case len(c.recipients) == 0 && toAge:
			return nil, fmt.Errorf("%s is plaintext; pass --recipient to encrypt it to %s", path, c.out)
		case toAge:
			f.format = clustersecrets.FormatAge
			fmt.Fprintf(a.stdout, "%s is plaintext; %s is age-encrypted to %s\n", path, c.out, strings.Join(c.recipients, ", "))
		}
	}
	if len(c.recipients) > 0 {
		f.recipients, f.recipientsGiven = c.recipients, true
	}
	if f.format != clustersecrets.FormatJSON && len(f.recipients) == 0 {
		return nil, fmt.Errorf("%s is encrypted and records no recipients to encrypt it to again; pass --recipient", path)
	}
	// Parse the recipients now, so that an invalid one fails before anything is changed.
	if _, err := a.ageRecipients(f.recipients); err != nil {
		if !f.recipientsGiven {
			err = fmt.Errorf("the recipients %s records: %w; chalkctl secrets sync --recipient replaces them", path, err)
		}
		return nil, err
	}
	return f, nil
}

// recipientsChanged reports whether --recipient gave different recipients from those the file
// records.
func (f *secretsFile) recipientsChanged() bool {
	return f.recipientsGiven && !slices.Equal(f.recipients, f.secrets.Recipients)
}

func (f *secretsFile) configurePublic(c changeFlags) error {
	if c.publicOut != "" {
		f.publicOut, f.publicNew = c.publicOut, true
		return mustNotExist(c.publicOut)
	}
	if c.out == "" && f.path != "-" {
		f.publicOut = filepath.Join(filepath.Dir(f.path), publicName(f.secrets))
		return matchesPublic(f.publicOut, f.secrets)
	}
	return nil
}

// publicName returns the file name of the public half of the secrets, <cluster>.pub.json.
func publicName(s clustersecrets.Secrets) string { return s.Cluster + ".pub.json" }

// matchesPublic checks that the public half at path belongs to these secrets before it is updated
// in place. It must be for the same cluster, and the secrets must have or accept each of its
// cluster CAs. An accepted CA occurs after the switch of a rotation that was written with --out. A
// missing file is fine, because it will be created.
func matchesPublic(path string, secrets clustersecrets.Secrets) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	public, err := clustersecrets.ReadPublic(data)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if public.Cluster != secrets.Cluster {
		return fmt.Errorf("%s is the public half of cluster %s, not of %s; write the public half to a new file with --public-out", path, public.Cluster, secrets.Cluster)
	}
	have, err := pki.Fingerprints(pki.Bundle(public.CA...))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	known, err := pki.Fingerprints(secrets.CABundle())
	if err != nil {
		return err
	}
	for _, fp := range have {
		if !slices.Contains(known, fp) {
			return fmt.Errorf("%s holds a cluster CA the secrets file neither holds nor accepts; it belongs to other secrets. Write the public half to a new file with --public-out", path)
		}
	}
	return nil
}

// written describes where the changes went and what the operator should do with the files.
func (f *secretsFile) written() string {
	first := "replace the secrets file with it"
	switch {
	case f.inPlace() && f.duringRotation:
		first = "the version from before the rotation is " + clustersecrets.PreviousOf(f.path)
	case f.inPlace():
		first = "the previous version is " + clustersecrets.PreviousOf(f.path)
	}
	what := []string{first}
	if f.publicOut == "" {
		what = append(what, publicName(f.secrets)+" still holds the previous public half (--public-out writes the new one)")
	} else {
		what = append(what, f.publicOut+" holds the new public half")
	}
	return strings.Join(what, "; ")
}

// mustNotExist fails if the file that a command should create already exists.
func mustNotExist(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s exists; --out and --public-out write new files", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (a *app) ageRecipients(recipients []string) ([]age.Recipient, error) {
	var parsed []age.Recipient
	for _, r := range recipients {
		rec, err := agefile.ParseRecipient(r, a.pluginUI())
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, rec)
	}
	return parsed, nil
}

// writeSecretsFile writes the secrets and their public half to the places openSecrets chose. An
// encrypted file records its recipients, and they are also printed.
func (a *app) writeSecretsFile(f *secretsFile, secrets clustersecrets.Secrets) error {
	// Every write increases the store version, so that materials taken from the file show which
	// version they came from.
	secrets.StoreVersion = f.secrets.StoreVersion + 1
	data, plain, err := a.encodeSecretsFile(f, secrets)
	if err != nil {
		return err
	}
	// While the file records a rotation, its previous version must stay the one from before the
	// rotation. Each phase writes the file, but the user needs to be able to go back to the state
	// before the first phase.
	rotating := f.secrets.Rotating()
	switch {
	case f.inPlace() && rotating:
		err = f.file.Overwrite(data)
	case f.inPlace():
		err = f.file.Replace(data)
	case rotating && !f.outNew:
		err = clustersecrets.Overwrite(f.out, data, 0o600)
	default:
		err = a.writeOrReplace(f.out, data, 0o600, &f.outNew)
	}
	if errors.Is(err, clustersecrets.ErrChanged) {
		return fmt.Errorf("%s changed since chalkctl read it and was left as it is; look at what changed it, then run the command again", f.path)
	}
	if err := a.warnUnsynced(err); err != nil {
		return err
	}
	f.duringRotation = rotating
	if f.sops != nil {
		f.sops.ciphertext, f.sops.plaintext = data, plain
	}
	if f.format != clustersecrets.FormatJSON {
		a.sayRecipients(f.out, f.recipients)
	}
	f.secrets = secrets
	return a.writePublic(f)
}

// writePublic writes the public half of f's secrets to the place openSecrets chose. If the secrets
// file is written elsewhere without --public-out, it writes nothing.
func (a *app) writePublic(f *secretsFile) error {
	if f.publicOut == "" {
		return nil
	}
	public, err := encodePublic(f.secrets)
	if err != nil {
		return err
	}
	return a.warnUnsynced(a.writeOrReplace(f.publicOut, public, 0o644, &f.publicNew))
}

// encodeSecretsFile validates the secrets and encodes them in the format of f. An age-encrypted
// file is encrypted to f's recipients and records them. A SOPS file is patched with its own keys,
// and only then does plain contain the plaintext.
func (a *app) encodeSecretsFile(f *secretsFile, secrets clustersecrets.Secrets) (data, plain []byte, err error) {
	if f.format != clustersecrets.FormatJSON {
		secrets.Recipients = f.recipients
	}
	if err := secrets.Validate(); err != nil {
		return nil, nil, err
	}
	if f.sops != nil {
		plain, err = secrets.Encode()
		if err == nil {
			data, err = f.sops.encode(plain)
		}
		return data, plain, err
	}
	recipients, err := a.ageRecipients(f.recipients)
	if err != nil {
		return nil, nil, err
	}
	data, err = secrets.EncodeAs(f.format, recipients...)
	return data, nil, err
}

// secretsCodec decodes and encodes a secrets file that a rotation locks for each write. It uses the
// identities and recipients of the command's file f, and decrypts only bytes it has not read or
// written before. Once the file is written, it writes the public half under the same lock.
type secretsCodec struct {
	ctx context.Context
	a   *app
	sf  flavor.SecretsFlags
	f   *secretsFile
}

func (c secretsCodec) Decode(data []byte) (clustersecrets.Secrets, error) {
	f := c.f
	if f.read != nil && bytes.Equal(data, f.read) {
		return f.decoded.Clone()
	}
	var s clustersecrets.Secrets
	if f.sops == nil {
		var err error
		if s, err = c.a.decodeSecrets(c.ctx, c.sf, f.path, data); err != nil {
			return clustersecrets.Secrets{}, err
		}
	} else {
		// The next write patches this ciphertext. The place for the public half stays as the
		// command chose it.
		var err error
		if s, f.sops, err = decodeSOPS(c.ctx, c.a.stderr, f.path, data); err != nil {
			return clustersecrets.Secrets{}, err
		}
	}
	f.decrypts++
	// If another writer encrypted the file to other recipients, keep those, unless --recipient was
	// given.
	if f.format != clustersecrets.FormatJSON && !f.recipientsGiven {
		f.recipients = s.Recipients
	}
	f.read, f.decoded = slices.Clone(data), s
	return s.Clone()
}

func (c secretsCodec) Encode(s clustersecrets.Secrets) ([]byte, error) {
	data, plain, err := c.a.encodeSecretsFile(c.f, s)
	if err != nil {
		return nil, err
	}
	if c.f.sops != nil {
		c.f.sops.ciphertext, c.f.sops.plaintext = data, plain
	}
	if c.f.format != clustersecrets.FormatJSON {
		s.Recipients = c.f.recipients
	}
	decoded, err := s.Clone()
	if err != nil {
		return nil, err
	}
	c.f.read, c.f.decoded = slices.Clone(data), decoded
	return data, nil
}

// Written writes the public half of the secrets that were just written. The file's lock is still
// held, so a rotation of another cluster cannot write its public half before this one.
func (c secretsCodec) Written(s clustersecrets.Secrets) error {
	c.f.secrets = s
	return c.a.writePublic(c.f)
}

// writeOrReplace creates the file if *create is set, and then clears *create. Otherwise it replaces
// the file in place and keeps its previous version. In both cases it syncs the directory
// afterwards.
func (a *app) writeOrReplace(path string, data []byte, perm fs.FileMode, create *bool) error {
	if !*create {
		return clustersecrets.Replace(path, data, perm)
	}
	err := clustersecrets.Create(path, data, perm)
	if _, ok := errors.AsType[*clustersecrets.UnsyncedError](err); err == nil || ok {
		*create = false
	}
	return err
}

// warnUnsynced turns the error for a directory that could not be synced into a warning. The file
// itself was written, and the next write tries the sync again.
func (a *app) warnUnsynced(err error) error {
	if _, ok := errors.AsType[*clustersecrets.UnsyncedError](err); ok {
		fmt.Fprintf(a.stderr, "chalkctl: warning: %v\n", err)
		return nil
	}
	return err
}
