// Package chalkctl is the chalkctl command, which installs and operates chalkos clusters. New
// returns its command tree with the flavors a program passes. Programs can run the tree or add it
// to their own.
package chalkctl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"filippo.io/age"
	"github.com/spf13/cobra"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/fleet/kube"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/statusview"
	"github.com/chalkos-dev/chalkos/pkg/version"
)

// app is the environment that all commands share. Its streams are those of the running command, so
// tests and programs that embed chalkctl can capture them.
type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	// home is the user's home directory, where age and SSH keys are looked up.
	home string
	// configDir is the directory of the contexts' config file, $XDG_CONFIG_HOME/chalkos. If empty,
	// no contexts are read.
	configDir string
	// clientContext is the context whose client file the running command authenticates with.
	// Messages about that file mention it. It is empty when the file comes from --client.
	clientContext string
	// clientContextSecrets is the secrets file of clientContext, or empty. A command that
	// authenticates with the context's client reads it only for the materials check of an upgrade.
	clientContextSecrets string
	// readSecret asks for a secret on the terminal without echoing it.
	readSecret func(ctx context.Context, prompt string) ([]byte, error)
	// pollInterval is the time between two checks of a node that chalkctl waits for. Zero means
	// three seconds. Tests set it.
	pollInterval time.Duration
	// unhealthyGrace is how long a settled boot may stay unhealthy before the wait for a reboot
	// gives up. Zero means a minute. Tests set it.
	unhealthyGrace time.Duration
	// ask asks for a line on the terminal, for confirm. If nil, confirm asks on standard input when
	// that is a terminal. Tests set it.
	ask func(ctx context.Context, prompt string) (string, error)
	// yes is the running command's --yes, which skips the confirmation.
	yes bool
	// release is chalkctl's release, which is compared with that of the nodes. If empty,
	// version.Version is used. Tests set it.
	release string
	// releases warns when the running command meets nodes of another release.
	releases *releaseCheck
	// warnedFiles are the private key files the running command has already warned about.
	warnedFiles *warnedOnce
	// flavors are the flavors chalkctl knows, in the order given. sdk are their SDK flavors.
	// setFlavors sets both.
	flavors []flavor.Plugin
	sdk     sdkflavor.Set
	// executor identifies chalkctl's runs on the nodes, such as "chalkctl/alice@x1#3f9a". stateHome
	// is $XDG_STATE_HOME, or empty for ~/.local/state. New sets both.
	executor, stateHome string
	// cacheHome is $XDG_CACHE_HOME or ~/.cache, where chalkctl caches the descriptors it reads. If
	// empty, nothing is cached. New sets it.
	cacheHome string
	// args is the command line given to New. It decides which flavor commands chalkctl adds: those
	// of the fleet's images, or those of the node at --address (fromNode).
	args     []string
	fromNode *flavorCommands
	// sources are the secret sources to reuse when a flavor command read from a node runs again,
	// because standard input can be read only once. If nil, the command creates its own.
	sources *secretSources
	// documents caches the cluster files the running command has read, by absolute path, so each is
	// parsed once. If nil, they are read at each call.
	documents map[string]*fleet.Documents
	// identityParses caches the age identities the running command has parsed, by their files, so a
	// passphrase is asked for only once. If nil, they are parsed at each call.
	identityParses *identityCache
	// declaredWarned are the warnings of the declared-materials preflight the running command has
	// already printed.
	declaredWarned *warnedOnce
	// kube returns the client for a location's Kubernetes cluster. If nil, the kubeconfig is read.
	// Tests set it.
	kube func(kube.Location) (ctrlclient.Client, error)
	// registry returns the reader, with credentials, for images in registries. fleet calls it at
	// the first read. If nil, only the default keychain is used.
	registry func() (ociimage.Reader, error)
}

// Options are the options of New.
type Options struct {
	// Flavors are the flavors chalkctl knows. A flavor's own program passes them; cmd/chalkctl
	// passes none.
	Flavors []flavor.Plugin
	// Args is the command line the command tree will run, without the program's name. chalkctl uses
	// it to add the flavor commands of the images in the cluster files. If nil, none are added, as
	// for the generated reference pages.
	Args []string
}

// New returns chalkctl's root command with the flavors of opts. It finds age and SSH keys in the
// user's home directory and asks for secrets on the terminal. It panics when two flavors share a
// name, which is a programming error.
func New(opts Options) *cobra.Command {
	home, _ := os.UserHomeDir()
	a := &app{home: home, configDir: contexts.Dir(), readSecret: ttySecret}
	a.executor, a.stateHome = executorName(), os.Getenv("XDG_STATE_HOME")
	a.cacheHome, a.args = os.Getenv("XDG_CACHE_HOME"), opts.Args
	if a.cacheHome == "" && home != "" {
		a.cacheHome = filepath.Join(home, ".cache")
	}
	a.setFlavors(opts.Flavors)
	if err := a.sdk.Check(); err != nil {
		panic(err)
	}
	return newCommand(a)
}

// with returns a copy of the environment with the streams of cmd.
func (a *app) with(cmd *cobra.Command) *app {
	c := *a
	c.stdin, c.stdout, c.stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	return &c
}

func newCommand(a *app) *cobra.Command {
	root := cli.Root(&cobra.Command{
		Use:     "chalkctl",
		Short:   "Install and operate chalkos clusters",
		Long:    rootLong,
		Example: rootExample,
		// A flag before a subcommand's name belongs to the command before it. That command has no
		// such flag, so this is a usage error.
		TraverseChildren: true,
		// Before a command runs, fill the flags it was not given from the context in effect.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return a.with(cmd).selectContext(cmd) },
	})
	root.PersistentFlags().String(contextFlag, "", "context to run the command with, of those chalkctl context list shows (default $"+contexts.Env+", else ./chalkos.yaml when it exists and is not the current context's, else the current context)")

	gen := cli.Group(&cobra.Command{Use: "gen", Short: "Generate files of a cluster", Long: genLong, Example: genExample})
	gen.AddCommand(a.genSecretsCommand())
	node := cli.Group(&cobra.Command{Use: "node", Short: "Manage one node: access, image, reboot and diagnostics", Long: nodeLong, Example: nodeExample})
	node.AddCommand(a.nodeRenewCommand(), a.nodeCertificateCommand(), a.nodeDiagCommand(), a.nodeActivateCommand(), a.nodeRebootCommand(), a.nodeStateCommand(), a.nodeHookCommand(),
		a.nodeRemoveCommand(), a.nodeRevokeCommand(), a.nodeUnrevokeCommand(), a.pruneRevocationsCommand())
	config := cli.Group(&cobra.Command{Use: "config", Short: "Deliver a node's config and act on its trial or pending config", Long: configLong, Example: configExample})
	config.AddCommand(a.applyConfigCommand(false), a.confirmConfigCommand(), a.rollbackConfigCommand(), a.discardPendingCommand())
	client := cli.Group(&cobra.Command{Use: "client", Short: "Manage client files", Long: clientLong, Example: clientExample})
	clientNew := a.clientNewCommand()
	client.AddCommand(clientNew)
	storage := cli.Group(&cobra.Command{Use: "storage", Short: "Manage a node's volumes", Long: storageLong, Example: storageExample})
	storage.AddCommand(a.resetVolumeCommand())
	secureboot := cli.Group(&cobra.Command{Use: "secureboot", Short: "Create Secure Boot keys and enrol them in a node's firmware", Long: securebootLong, Example: securebootExample})
	secureboot.AddCommand(a.securebootNewCommand(), a.securebootEnrollCommand())
	root.AddGroup(&cobra.Group{ID: setUpGroup, Title: "Set up:"}, &cobra.Group{ID: operateGroup, Title: "Operate:"})
	inGroup(root, setUpGroup, gen, a.secretsCommand(), a.installCommand(), client, a.contextGroup(), secureboot)
	clusterGroup := cli.Group(&cobra.Command{Use: "cluster", Short: "Move a cluster between chalkctl and the chalkos controller", Long: clusterLong, Example: clusterExample})
	clusterGroup.AddCommand(a.clusterImportCommand(), a.clusterExportCommand())
	run := cli.Group(&cobra.Command{Use: "run <flavor> <operation>", Short: "Run an operation of a flavor of the cluster's images", Long: runLong, Example: runExample, Annotations: map[string]string{groupAnnotation: "true"}})
	inGroup(root, operateGroup,
		a.statusCommand(), a.logsCommand(), a.disksCommand(), a.applyConfigCommand(true), config,
		a.upgradeCommand(), node, storage, a.rotateCommand(), run, a.runsCommand(), clusterGroup, a.validateCommand(), a.recoveryKeyCommand(),
	)
	root.AddCommand(versionCommand())
	groups := map[string]*cobra.Command{"": root, "node": node}
	for _, p := range a.flavors {
		c, ok := p.(flavor.Commands)
		if !ok {
			continue
		}
		for group, cmds := range c.Commands(host{a}) {
			if group == "" {
				// A flavor's commands at the root form their own group with the flavor's title.
				root.AddGroup(&cobra.Group{ID: p.Flavor().Name(), Title: c.Title() + ":"})
				inGroup(root, p.Flavor().Name(), cmds...)
				continue
			}
			groups[group].AddCommand(cmds...)
		}
	}
	declare(root, clientNew)
	a.addFlavorCommands(root, run)
	return root
}

// The groups of the root's commands in its help. Each flavor adds one more.
const (
	setUpGroup   = "setup"
	operateGroup = "operate"
)

// inGroup adds cmds to parent in the group id.
func inGroup(parent *cobra.Command, id string, cmds ...*cobra.Command) {
	for _, c := range cmds {
		c.GroupID = id
	}
	parent.AddCommand(cmds...)
}

// command sets cmd to call run with an environment made for that call.
func (a *app) command(cmd *cobra.Command, run func(a *app, ctx context.Context, args []string) error) *cobra.Command {
	cmd.RunE = func(c *cobra.Command, args []string) error {
		commandApp, ctx := a.with(c), c.Context()
		var identities []string
		if c.Flags().Lookup("identity") != nil {
			identities, _ = c.Flags().GetStringArray("identity")
		}
		if c.Flags().Lookup("yes") != nil {
			commandApp.yes, _ = c.Flags().GetBool("yes")
		}
		commandApp.warnedFiles, commandApp.declaredWarned = &warnedOnce{}, &warnedOnce{}
		commandApp.documents = map[string]*fleet.Documents{}
		commandApp.identityParses = &identityCache{parsed: map[string]func() ([]age.Identity, error){}}
		// The reader loads the command's credentials at the first image read, with the command's
		// context. By then clusterSecrets has chosen the secrets file.
		runCtx := ctx
		commandApp.registry = func() (ociimage.Reader, error) { return commandApp.registryReader(runCtx, c) }
		if err := commandApp.chooseCredentials(ctx, c); err != nil {
			return err
		}
		commandApp.releases = &releaseCheck{ours: cmp.Or(a.release, version.Version), stderr: commandApp.stderr}
		sources := a.sources
		if sources == nil {
			sources = &secretSources{ctx: ctx, app: commandApp, identities: identities}
		}
		runCtx = context.WithValue(ctx, secretSourcesKey{}, sources)
		return fencedOut(run(commandApp, runCtx, args))
	}
	return cmd
}

// Execute runs chalkctl's command tree with ctx, prints its error and returns the exit status:
//
//   - 2 after a usage error, which also prints the command's usage
//   - 130 when ctx ended, as after SIGINT
//   - 75 when another run took over the cluster
//   - 1 after any other error
func Execute(ctx context.Context, root *cobra.Command) int {
	for _, w := range warnings(root) {
		fmt.Fprintln(root.ErrOrStderr(), w)
	}
	return cli.Execute(ctx, root, cli.Options{Interruptible: true, Hint: hint})
}

// hint returns advice for the operator about err, which chalkctl prints after the error.
func hint(err error) string {
	if errors.Is(err, ociimage.ErrNoReferrer) {
		return "push the container image's OCI layout with chalkbuild push, which pushes its contract with it, or name its build's image directory as the image's source"
	}
	return ""
}

// poll returns the time between two checks of the nodes' status.
func (a *app) poll() time.Duration {
	if a.pollInterval > 0 {
		return a.pollInterval
	}
	return 3 * time.Second
}

// table returns a writer that aligns tab-separated columns on standard output. The caller must
// flush it.
func (a *app) table() *tabwriter.Writer {
	return statusview.Table(a.stdout)
}

// versionCommand is chalkctl version, which needs no credentials.
func versionCommand() *cobra.Command {
	cmd := version.Command("chalkctl")
	cmd.Annotations = flavor.Meta{Credentials: flavor.NoCredentials}.Annotations()
	return cmd
}
