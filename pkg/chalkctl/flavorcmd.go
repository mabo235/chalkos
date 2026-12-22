package chalkctl

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	"github.com/chalkos-dev/chalkos/pkg/sdk/operation"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// flavorsGroup is the group of the root's help that lists the flavor commands.
const flavorsGroup = "flavors"

// warningsAnnotation is the annotation on the root command for the warnings from building the
// flavor commands. Execute prints them.
const warningsAnnotation = "chalkctl.warnings"

// operationTimeout is the default of --timeout: how long an operation repeats hook steps that
// answer RETRY.
const operationTimeout = 10 * time.Minute

// flavorCommands is a flavor found in the images of the cluster files or on the node at --address.
// bundles has its descriptor for each cluster whose images carry it.
type flavorCommands struct {
	name     string
	bundles  map[string]*orchestration.Bundle
	clusters []string
	// primary is the cluster of --cluster or the context, whose descriptor bundle prefers.
	primary string
}

// bundle returns the descriptor the commands are built from. It is that of the primary cluster if
// its images carry the flavor, or else that of the first cluster by name.
func (f *flavorCommands) bundle() *orchestration.Bundle {
	if b, ok := f.bundles[f.primary]; ok {
		return b
	}
	return f.bundles[f.clusters[0]]
}

// addFlavorCommands adds a command for each flavor in the fleet's images, with its name and
// aliases, and a subcommand for each operation. The commands are added to the root, where the help
// lists them, and to run.
//
// The descriptors come from an image directory's own files, or else from the cache, which also has
// those of images in registries. Two sources are used only when the command line has a command
// chalkctl does not know:
//
//   - Registries are then read.
//   - With --address, the node is asked if no image of the fleet has the flavor.
//
// chalkctl's own commands always win over a flavor's command with the same name. A name that two
// flavors claim is dropped for both.
func (a *app) addFlavorCommands(root, run *cobra.Command) {
	if a.args == nil {
		return
	}
	scan := scanFlags(a.args)
	a.scanContext(&scan)
	// cobra adds help and completion only when the command runs, but they count as chalkctl's own
	// commands too.
	known := func(name string) bool {
		if name == "help" || name == "completion" {
			return true
		}
		c, _, err := root.Find([]string{name})
		return err == nil && c != root
	}
	// Only a command line with a flavor or run reads images from registries. Help and completion
	// never do.
	unknown := scan.word != "" && !strings.HasPrefix(scan.word, "__complete") && (!known(scan.word) || scan.word == "run")
	found, problems := a.fleetFlavors(scan, unknown && !scan.help)
	if a.fromNode != nil {
		found = append(found, a.fromNode)
	}
	for _, f := range found {
		f.primary = scan.cluster
	}
	claims := map[string][]string{}
	for _, f := range found {
		for _, n := range f.bundle().Descriptor.Commands.Names {
			if !slices.Contains(claims[n], f.name) {
				claims[n] = append(claims[n], f.name)
			}
		}
	}
	var warnings []string
	if unknown {
		// Without these warnings, the user would only see that the flavor is an unknown command.
		warnings = append(warnings, problems...)
	}
	for _, n := range slices.Sorted(maps.Keys(claims)) {
		if len(claims[n]) > 1 && !known(n) {
			warnings = append(warnings, fmt.Sprintf("chalkctl: warning: the alias %s of flavors %s is ambiguous; use their names", n, strs.And(claims[n])))
		}
	}
	if len(warnings) > 0 {
		root.Annotations = map[string]string{warningsAnnotation: strings.Join(warnings, "\n")}
	}
	// A flavor name that is also one of chalkctl's own commands is only available under run.
	var listed []string
	for _, f := range found {
		var names, runNames []string
		for _, n := range f.bundle().Descriptor.Commands.Names {
			if len(claims[n]) != 1 || slices.Contains(runNames, n) {
				continue
			}
			runNames = append(runNames, n)
			if !known(n) {
				names = append(names, n)
			}
		}
		if len(runNames) > 0 {
			run.AddCommand(a.flavorCommand(f, runNames))
		}
		if len(names) == 0 {
			continue
		}
		listed = append(listed, f.name)
		cmd := a.flavorCommand(f, names)
		cmd.GroupID = flavorsGroup
		root.AddCommand(cmd)
	}
	if len(listed) > 0 {
		root.AddGroup(&cobra.Group{ID: flavorsGroup, Title: "Flavors (from the cluster's images):"})
	}
	if a.fromNode == nil && scan.address && unknown {
		// The node at --address may have the flavor on the command line.
		word := scan.word
		parent := root
		if word == "run" {
			word, parent = scan.second, run
		}
		if word != "" && !slices.Contains(listed, word) && claims[word] == nil {
			parent.AddCommand(a.nodeFlavorCommand(word))
		}
	}
	for _, parent := range []*cobra.Command{root, run} {
		unknownNamesFlavors(parent, listed)
	}
}

// unknownNamesFlavors adds the flavors chalkctl found to parent's unknown command error.
func unknownNamesFlavors(parent *cobra.Command, flavors []string) {
	if len(flavors) == 0 {
		return
	}
	check := parent.Args
	parent.Args = func(cmd *cobra.Command, args []string) error {
		err := check(cmd, args)
		if err == nil {
			return nil
		}
		msg := strings.TrimPrefix(err.Error(), cli.ErrUsage.Error()+": ")
		head, rest, cut := strings.Cut(msg, "\n")
		if cut {
			rest = "\n" + rest
		}
		return cli.Usagef("%s (flavors of the cluster files: %s)%s", head, strings.Join(flavors, ", "), rest)
	}
}

// warnings returns the warnings that addFlavorCommands stored, for Execute to print.
func warnings(root *cobra.Command) []string {
	if w := root.Annotations[warningsAnnotation]; w != "" {
		return strings.Split(w, "\n")
	}
	return nil
}

// scanned is what chalkctl reads from its command line before it builds its commands: --file, the
// cluster, the context, whether --address is given, and the first two words that are not flags.
type scanned struct {
	file, cluster, context string
	address, help          bool
	word, second           string
}

// scanFlags reads --file, --cluster, --context and --address from anywhere in args and skips all
// other flags.
func scanFlags(args []string) scanned {
	var s scanned
	var addresses []string
	fs := pflag.NewFlagSet("chalkctl", pflag.ContinueOnError)
	fs.ParseErrorsAllowlist.UnknownFlags = true
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.StringVarP(&s.file, "file", "f", "", "")
	fs.StringVarP(&s.cluster, "cluster", "c", "", "")
	fs.StringVar(&s.context, contextFlag, "", "")
	fs.StringArrayVar(&addresses, "address", nil, "")
	fs.BoolVarP(&s.help, "help", "h", false, "")
	_ = fs.Parse(args)
	s.address = len(addresses) > 0
	words := fs.Args()
	if len(words) > 0 {
		s.word = words[0]
	}
	if len(words) > 1 {
		s.second = words[1]
	}
	return s
}

// fleetFlavors returns the flavors in the fleet's images that declare commands, sorted by name. It
// also returns warnings for cluster files and images it could not read. Images in registries are
// read only with registry: always for a tag, and for a pinned digest only if the cache lacks it.
// SIGINT stops the reads.
func (a *app) fleetFlavors(scan scanned, registry bool) ([]*flavorCommands, []string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	docs, err := a.loadDocuments(ctx, flavor.ClusterFlags{File: scan.file})
	if err != nil {
		return nil, []string{"chalkctl: warning: the cluster files: " + err.Error()}
	}
	if docs == nil {
		return nil, nil
	}
	cache := a.descriptorCache()
	byName := map[string]*flavorCommands{}
	var problems []string
	for _, name := range docs.ClusterNames() {
		c, _ := docs.Cluster(name)
		for _, p := range c.Pools {
			// The loader has checked that the cluster defines its pools' images.
			img, _ := c.Image(p.Spec.ImageName)
			b, err := imageBundle(c, img.Source, cache, registry)
			if err != nil {
				problems = append(problems, fmt.Sprintf("chalkctl: warning: the image %s of cluster %s: %v", p.Spec.ImageName, c.Name(), err))
				continue
			}
			if b == nil || b.Descriptor == nil || b.Descriptor.Commands == nil || len(b.Descriptor.Commands.Names) == 0 {
				continue
			}
			f := byName[b.Descriptor.Flavor]
			if f == nil {
				f = &flavorCommands{name: b.Descriptor.Flavor, bundles: map[string]*orchestration.Bundle{}}
				byName[f.name] = f
			}
			if _, ok := f.bundles[c.Name()]; !ok {
				f.bundles[c.Name()] = b
				f.clusters = append(f.clusters, c.Name())
			}
		}
	}
	var out []*flavorCommands
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		f := byName[name]
		slices.Sort(f.clusters)
		out = append(out, f)
	}
	return out, problems
}

// noDescriptor is what the cache stores for an image without a descriptor.
const noDescriptor = "none"

// imageBundle returns the descriptor of the image src, or nil if it has none.
//
//   - For an image directory it reads the directory's files and caches them. If the directory is
//     gone, it uses the cache.
//   - For an image in a registry without registry set, as for help and completion, it uses only the
//     cache.
//   - With registry set, a tag is read from the registry, with the cache as fallback. A pinned
//     digest is read only if the cache lacks it. The cache also records that a pinned image has no
//     descriptor, so it is never read twice.
//
// An error means that reading failed and the cache had no entry either.
func imageBundle(c *fleet.Cluster, src fleet.ImageSource, cache descriptorCache, registry bool) (*orchestration.Bundle, error) {
	key := imageKey(src, c.ImageArchitecture(src.OCI))
	cached := func() (*orchestration.Bundle, bool) {
		digest, ok := cache.image(key)
		if !ok {
			return nil, false
		}
		if digest == noDescriptor {
			return nil, true
		}
		return cache.get(digest)
	}
	pinned := strings.HasPrefix(key, "sha256-")
	var orch, hooks []byte
	switch {
	case src.Directory != "" && dirExists(src.Directory):
		var err error
		if orch, err = readOptional(filepath.Join(src.Directory, orchestration.File)); err != nil {
			return nil, err
		}
		if hooks, err = readOptional(filepath.Join(src.Directory, hook.TableFile)); err != nil {
			return nil, err
		}
	case src.OCI == "" || !registry || pinned:
		if b, ok := cached(); ok || src.OCI == "" || !registry {
			return b, nil
		}
		fallthrough
	default:
		art, err := c.Artifact(src.OCI)
		if err != nil {
			if b, ok := cached(); ok {
				return b, nil
			}
			return nil, err
		}
		orch, hooks = art.Contract.Orchestration, art.Contract.Hooks
	}
	b, err := orchestration.Load(orch, hooks)
	if err != nil {
		return nil, err
	}
	switch {
	case b == nil:
		_ = cache.putImage(key, noDescriptor)
	case cache.put(b.Digest, orch, hooks) == nil:
		_ = cache.putImage(key, b.Digest)
	}
	return b, nil
}

func dirExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// operationFlags are the flags that every operation of a flavor takes. They are defined on the
// flavor's command.
type operationFlags struct {
	node      nodeFlags
	timeout   time.Duration
	overwrite bool
}

// flavorCommand returns the command of the flavor f, with a subcommand for each operation. The
// first of names is the command's name; the others are its aliases.
func (a *app) flavorCommand(f *flavorCommands, names []string) *cobra.Command {
	d := f.bundle().Descriptor
	ops := slices.Sorted(maps.Keys(d.Operations))
	short := strings.Join(ops, ", ")
	if len(names) > 1 {
		short += " (also " + strings.Join(names[1:], ", ") + ")"
	}
	cmd := cli.Group(&cobra.Command{
		Use:     names[0],
		Aliases: names[1:],
		Short:   short,
		Long: fill(fmt.Sprintf("Runs the operations of the %s flavor, which the descriptor of its images names. "+
			"Each operation's help says what it does and which credentials it needs.", f.name)),
	})
	var of operationFlags
	pf := cmd.PersistentFlags()
	of.node.RegisterClient(pf)
	of.node.RegisterRuns(pf)
	pf.DurationVar(&of.timeout, "timeout", operationTimeout, "how long the whole operation may run; a step whose hook answers RETRY is asked again until then")
	pf.BoolVar(&of.overwrite, "overwrite", false, "replace the files of the operation's outputs")
	for _, op := range ops {
		cmd.AddCommand(a.operationCommand(f, op, &of))
	}
	return cmd
}

// operationCommand returns the command of the flavor's operation op. It has a flag for each
// argument and output, plus the flavor's flags.
func (a *app) operationCommand(f *flavorCommands, op string, of *operationFlags) *cobra.Command {
	o := f.bundle().Descriptor.Operations[op]
	needsSecrets := len(o.DerivesFrom) > 0 || slices.ContainsFunc(o.Steps, func(s orchestration.OpStep) bool { return s.Engine == orchestration.EngineIssue })
	creds := operationCredentials(f.bundle(), o, needsSecrets)
	schemas, _ := orchestration.ArgSchemas(o)
	values := map[string]any{}
	outputs := map[string]*string{}
	var cmd *cobra.Command
	cmd = a.command(&cobra.Command{
		Use:         op,
		Short:       o.Help,
		Long:        paragraphs(o.Help, fill("The command needs "+needs(creds)+".")),
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: creds}.Annotations(),
	}, func(a *app, ctx context.Context, _ []string) error {
		// Pass only flags that were given. The descriptor of the chosen cluster provides the
		// defaults of the others.
		args := map[string]any{}
		for name, v := range values {
			if !cmd.Flags().Changed(orchestration.FlagName(name)) {
				continue
			}
			if d, ok := v.(*durationText); ok {
				if _, err := time.ParseDuration(string(*d)); err != nil {
					return cli.Usagef("--%s %q: %v", orchestration.FlagName(name), string(*d), err)
				}
			}
			args[name] = flagValue(v)
		}
		paths := map[string]string{}
		for name, p := range outputs {
			if *p != "" {
				paths[name] = *p
			}
		}
		return a.runOperation(ctx, f, op, of, args, paths, needsSecrets)
	})
	fs := cmd.Flags()
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		s := schemas[name]
		usage := s.Description
		if usage == "" {
			usage = "the operation's argument " + name
		}
		flag := orchestration.FlagName(name)
		switch s.Type {
		case "boolean":
			def, _ := s.Default.(bool)
			values[name] = fs.Bool(flag, def, usage)
		case "integer":
			def, _ := s.Default.(float64)
			values[name] = fs.Int64(flag, int64(def), usage)
		case "array":
			var def []string
			if list, ok := s.Default.([]any); ok {
				for _, v := range list {
					def = append(def, fmt.Sprint(v))
				}
			}
			values[name] = fs.StringSlice(flag, def, usage+" (comma-separated or repeated)")
		default:
			def, _ := s.Default.(string)
			if s.Format == "duration" {
				values[name] = (*durationText)(fs.String(flag, def, usage+", a duration such as 8h"))
			} else {
				values[name] = fs.String(flag, def, usage)
			}
		}
	}
	for _, s := range o.Steps {
		if out := s.Output; out != nil {
			def := "standard output"
			if out.File != nil {
				def = out.File.Default
			}
			outputs[out.Name] = fs.String(orchestration.FlagName(out.Name), "", fmt.Sprintf("file to write the %s to, - for standard output (default %s)", out.Name, def))
		}
	}
	return cmd
}

// operationCredentials returns the credentials an operation needs. This is the secrets file if it
// issues from or reads the cluster's materials, or else the highest role its hooks need, at least
// reader.
func operationCredentials(b *orchestration.Bundle, o orchestration.Operation, needsSecrets bool) flavor.Credentials {
	if needsSecrets {
		return flavor.SecretsFile
	}
	creds := flavor.Reader
	for _, s := range o.Steps {
		e, _, ok := b.Hooks.Hook(s.Hook)
		switch {
		case !ok:
		case e.Role == string(flavor.Admin):
			creds = flavor.Admin
		case e.Role == string(flavor.Operator) && creds == flavor.Reader:
			creds = flavor.Operator
		}
	}
	return creds
}

// durationText is the flag value of a duration argument. time.ParseDuration checks it.
type durationText string

// flagValue converts a flag's value to the JSON value of an argument.
func flagValue(v any) any {
	switch v := v.(type) {
	case *bool:
		return *v
	case *int64:
		return *v
	case *[]string:
		out := []any{}
		for _, s := range *v {
			out = append(out, s)
		}
		return out
	case *durationText:
		return string(*v)
	case *string:
		return *v
	}
	return nil
}

// runOperation runs the operation op of the flavor f on the cluster chosen by the flags. That
// cluster's images must carry the flavor. The operation needs the secrets file if it issues from or
// reads the cluster's materials; otherwise a client file works too. If it calls a write hook, it
// first takes a fence. If its outputs derive from materials, the run is recorded in the cluster's
// outputs record.
func (a *app) runOperation(ctx context.Context, f *flavorCommands, op string, of *operationFlags, args map[string]any, outputs map[string]string, needsSecrets bool) error {
	nf := of.node
	if _, err := a.loadDocuments(ctx, nf.ClusterFlags); err != nil {
		return err
	}
	if nf.Cluster == "" && len(f.clusters) > 1 {
		return cli.Usagef("the clusters %s carry the flavor %s; name one with --cluster or a context", strs.And(f.clusters), f.name)
	}
	if nf.Cluster == "" && f.clusters[0] != "" {
		nf.Cluster = f.clusters[0]
	}
	b, ok := f.bundles[nf.Cluster]
	if !ok && nf.Cluster != "" && f.clusters[0] != "" {
		return fmt.Errorf("the images of cluster %s carry no flavor %s (the clusters %s do)", nf.Cluster, f.name, strs.And(f.clusters))
	}
	if !ok {
		b = f.bundle()
	}
	if _, ok := b.Descriptor.Operations[op]; !ok {
		return fmt.Errorf("the images of cluster %s give the flavor %s no operation %s", nf.Cluster, f.name, op)
	}
	// A node must never decide what chalkctl issues from the cluster's materials or reads of them.
	// Such an operation needs the descriptor of an image in the cluster files.
	if needsSecrets && f == a.fromNode {
		return fmt.Errorf("the operation %s issues from or reads the cluster's materials, and %s's descriptor came from the node --address names; name its image in cluster files and pass --file", op, f.name)
	}
	// In a cluster with one node, a bare --address belongs to that node.
	one := ""
	if nf.Address.Bare() != "" {
		c, err := a.loadCluster(ctx, nf.ClusterFlags)
		if err != nil {
			return err
		}
		if names := c.NodeNames(); len(names) == 1 {
			one = names[0]
		}
	}
	s, err := a.reach(ctx, nf, one, !needsSecrets)
	if err != nil {
		return err
	}
	c := s.cluster
	documents := map[string][]config.Document{}
	names := c.NodeNames()
	if c.Partial() {
		names = slices.Sorted(maps.Keys(s.addresses))
	}
	for _, name := range names {
		documents[name] = nil
		if !c.Partial() {
			nc, err := c.Config(name)
			if err != nil {
				return err
			}
			documents[name] = nc.Documents
		}
	}
	files := operation.Files{Paths: outputs, Overwrite: of.overwrite, Out: a.stdout, Written: map[string]string{}}
	req := operation.Request{
		Bundle: b, Name: op, Args: args, Cluster: c.name, Documents: documents, Sink: files, Log: a.stderr,
		Dial: func(_ context.Context, name string) (*client.Conn, error) {
			t, err := s.target(name)
			if err != nil {
				return nil, err
			}
			return dialInstalled(t)
		},
	}
	if s.creds.secrets != nil {
		req.Secrets = *s.creds.secrets
	}
	var fz *fencing
	if slices.ContainsFunc(b.Descriptor.Operations[op].Steps, func(st orchestration.OpStep) bool { return st.Hook != "" && b.Writes(st.Hook) }) {
		if ctx, fz, err = a.oneOff(ctx, s, nf.NodeFlags, f.name+" "+op, names...); err != nil {
			return err
		}
		defer fz.Close()
	}
	ctx, cancel := context.WithTimeout(ctx, of.timeout)
	defer cancel()
	res, err := operation.Run(ctx, req)
	if err != nil {
		return err
	}
	return a.recordOutputs(ctx, nf.NodeFlags, c, f.name+"/"+op, b.Descriptor.Operations[op], args, files.Written, res, fz)
}

// recordOutputs adds the run of an operation whose outputs derive from the cluster's materials to
// the cluster's outputs record. The entry has the files, the arguments, the material versions and
// when the certificate expires. Outputs on standard output are not recorded, because there is no
// file to refresh later; a message says so.
//
// The record is written under the run lock. fz is set if the run already holds that lock. This is
// not expected, because an operation with derivesFrom calls no write hook, but an unchecked
// descriptor might. Otherwise the lock is taken only for the write.
func (a *app) recordOutputs(ctx context.Context, f flavor.NodeFlags, c *cluster, name string, op orchestration.Operation, args map[string]any, written map[string]string, res *operation.Result, fz *fencing) error {
	if len(res.Materials) == 0 {
		return nil
	}
	for _, st := range op.Steps {
		if o := st.Output; o != nil && written[o.Name] == "" {
			fmt.Fprintf(a.stderr, "the %s went to standard output; chalkctl tracks outputs written to files alone\n", o.Name)
		}
	}
	if len(written) == 0 {
		return nil
	}
	put := func(rec *outputsRecord) (bool, error) {
		rec.put(outputEntry{Operation: name, Args: args, Files: written, Materials: res.Materials, Ran: time.Now().UTC(), Expires: res.Expires})
		return true, nil
	}
	var rec *outputsRecord
	var err error
	if fz != nil {
		if rec, err = readOutputs(fz.store.Dir(), runsName(c)); err == nil {
			put(rec)
			err = rec.save()
		}
	} else {
		rec, err = a.lockedOutputs(ctx, f, c, "run "+name, put)
	}
	if err != nil {
		return err
	}
	var issuers []string
	for _, v := range res.Materials {
		issuers = append(issuers, v.Name+", issued by "+v.Issuer)
	}
	fmt.Fprintf(a.stderr, "recorded in %s: derives from %s\n", rec.path, strings.Join(issuers, "; "))
	return nil
}

// nodeFlavorCommand returns a hidden command for word when no image of the fleet has that flavor
// command. It reads the contract of the node at --address. If the node's descriptor declares the
// command, it runs the command line again with it.
func (a *app) nodeFlavorCommand(word string) *cobra.Command {
	return a.command(&cobra.Command{
		Use:                word,
		Hidden:             true,
		DisableFlagParsing: true,
		Annotations:        flavor.Meta{Credentials: flavor.Reader}.Annotations(),
	}, func(ca *app, ctx context.Context, raw []string) error {
		var nf nodeFlags
		fs := pflag.NewFlagSet(word, pflag.ContinueOnError)
		fs.ParseErrorsAllowlist.UnknownFlags = true
		fs.SetOutput(io.Discard)
		nf.RegisterClient(fs)
		fs.BoolP("help", "h", false, "")
		_ = fs.Parse(raw)
		named, err := nf.Address.Resolve("")
		if err != nil || len(named) == 0 {
			return cli.Usagef("unknown command %q for \"chalkctl\"; name the node whose flavor it may be as --address NODE=ADDR", word)
		}
		node := slices.Sorted(maps.Keys(named))[0]
		// This command parses its flags without cobra. The --identity of its secret sources and the
		// values from the context therefore have to be set here.
		sources := &secretSources{ctx: ctx, app: ca, identities: nf.Secrets.Identities}
		ctx = context.WithValue(ctx, secretSourcesKey{}, sources)
		if err := ca.applyContext(ctx, fs, scanFlags(a.args).context); err != nil {
			return err
		}
		t, err := ca.clientTarget(ctx, nf, node)
		if err != nil {
			return err
		}
		var ct sdk.Contract
		if err := callNode(t, func(conn *client.Conn) error {
			ct, err = sdk.NodeContract(ctx, conn, t.cluster.flavors, node)
			return err
		}); err != nil {
			return err
		}
		b, err := orchestration.Load(ct.Orchestration, ct.Hooks)
		if err != nil {
			return fmt.Errorf("the descriptor of %s: %w", node, err)
		}
		if b == nil || b.Descriptor == nil || b.Descriptor.Commands == nil || !slices.Contains(b.Descriptor.Commands.Names, word) {
			return cli.Usagef("unknown command %q for \"chalkctl\": neither the cluster's images nor %s name a flavor command %s", word, node, word)
		}
		_ = ca.descriptorCache().put(ct.DescriptorDigest, ct.Orchestration, ct.Hooks)
		// Run the command line again with the node's flavor. Reuse the secrets read so far, because
		// standard input can be read only once.
		again := *a
		again.fromNode = &flavorCommands{name: b.Descriptor.Flavor, bundles: map[string]*orchestration.Bundle{"": b}, clusters: []string{""}}
		again.sources = sources
		root := newCommand(&again)
		root.SetArgs(a.args)
		root.SetIn(ca.stdin)
		root.SetOut(ca.stdout)
		root.SetErr(ca.stderr)
		_, err = root.ExecuteContextC(ctx)
		return err
	})
}
