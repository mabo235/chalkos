package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/revocation"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

type nodeRevokeFlags struct {
	node   nodeFlags
	reason string
	retire bool
}

// nodeRevokeCommand revokes all certificates issued for a name so far, or retires the name, in the
// cluster.
func (a *app) nodeRevokeCommand() *cobra.Command {
	var f nodeRevokeFlags
	cmd := a.command(&cobra.Command{
		Use:         "revoke <name>",
		Short:       "Revoke a name's certificates issued until now, or retire the name, on every node of the cluster",
		Long:        nodeRevokeLong,
		Example:     nodeRevokeExample,
		Args:        cli.ExactArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.nodeRevoke(ctx, f, pos[0]) })
	fs := cmd.Flags()
	registerListChange(&f.node.NodeFlags, fs)
	fs.StringVar(&f.reason, "reason", "", "why the name is revoked, kept with its cutoff")
	fs.BoolVar(&f.retire, "retire", false, "retire the name: no certificate is ever issued for it again, and the cluster's own software refuses it too")
	return cmd
}

// registerListChange registers the flags of a command that changes the revocation lists. They are
// those of any command that changes nodes.
func registerListChange(f *flavor.NodeFlags, fs *pflag.FlagSet) {
	f.Register(fs)
	f.RegisterRuns(fs)
}

type nodeRemoveFlags struct {
	node     nodeFlags
	keepName bool
}

// nodeRemoveCommand runs the remove phase of a node's flavor and then retires the node's name.
func (a *app) nodeRemoveCommand() *cobra.Command {
	var f nodeRemoveFlags
	cmd := a.command(&cobra.Command{
		Use:         "remove <node>",
		Short:       "Remove a node from its cluster: run its flavor's remove phase, then retire its name",
		Long:        nodeRemoveLong,
		Example:     nodeRemoveExample,
		Args:        cli.ExactArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.nodeRemove(ctx, f, pos[0]) })
	fs := cmd.Flags()
	registerListChange(&f.node.NodeFlags, fs)
	fs.BoolVar(&f.keepName, "keep-name", false, "keep the name, for a node reinstalled under it: revoke it with chalkctl node revoke before the install")
	return cmd
}

// nodeRemove runs the remove phase from the descriptor of the cluster's images for the node, under
// the cluster's run lock and fence. It then retires the name unless keepName is set. If the remove
// phase fails, the name is not retired.
func (a *app) nodeRemove(ctx context.Context, f nodeRemoveFlags, name string) error {
	r, err := a.openRevocation(ctx, f.node, "node remove", name)
	if err != nil {
		return err
	}
	defer r.close()
	if err := r.change.Fence(ctx); err != nil {
		return err
	}
	r.change.RunPending(ctx)
	if !r.change.Listed(name) {
		return fmt.Errorf("no MachinePool or Machine of the cluster files declares %s", name)
	}
	if err := r.change.RemovePhase(ctx, name, fmt.Sprintf("remove-%s-%d", name, time.Now().UnixNano())); err != nil {
		return fmt.Errorf("the remove phase of %s stopped: %w; the name is not retired, run chalkctl node remove %s again", name, err, name)
	}
	if f.keepName {
		fmt.Fprintf(a.stdout, "removed: %s. Its name stays: revoke it with chalkctl node revoke %s before you install a node under it again\n", name, name)
		return nil
	}
	return a.revokeIn(ctx, r, nodeRevokeFlags{node: f.node, reason: "removed", retire: true}, name)
}

// nodeUnrevokeCommand removes the cutoff of a name.
func (a *app) nodeUnrevokeCommand() *cobra.Command {
	var f nodeFlags
	cmd := a.command(&cobra.Command{
		Use:         "unrevoke <name>",
		Short:       "Drop a name's cutoff on every node of the cluster",
		Long:        nodeUnrevokeLong,
		Example:     nodeUnrevokeExample,
		Args:        cli.ExactArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, pos []string) error { return a.nodeUnrevoke(ctx, f, pos[0]) })
	registerListChange(&f.NodeFlags, cmd.Flags())
	return cmd
}

// pruneRevocationsCommand removes the cutoffs whose certificates have all expired.
func (a *app) pruneRevocationsCommand() *cobra.Command {
	var f nodeFlags
	cmd := a.command(&cobra.Command{
		Use:         "prune-revoked",
		Short:       "Drop the cutoffs whose certificates have all expired",
		Long:        pruneRevocationsLong,
		Example:     pruneRevocationsExample,
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, _ []string) error { return a.pruneRevocations(ctx, f) })
	registerListChange(&f.NodeFlags, cmd.Flags())
	return cmd
}

func (a *app) nodeRevoke(ctx context.Context, f nodeRevokeFlags, name string) error {
	r, err := a.openRevocation(ctx, f.node, "node revoke", name)
	if err != nil {
		return err
	}
	defer r.close()
	if err := r.change.Fence(ctx); err != nil {
		return err
	}
	r.change.RunPending(ctx)
	return a.revokeIn(ctx, r, f, name)
}

// revokeIn revokes or retires the name as part of r, which has the cluster's run lock and fence.
func (a *app) revokeIn(ctx context.Context, r *listChange, f nodeRevokeFlags, name string) error {
	var e clustersecrets.Revocation
	from, err := r.lists(ctx, func(s *clustersecrets.Secrets) error {
		if !f.retire {
			var err error
			e, err = s.Revoke(name, f.reason, time.Now())
			return err
		}
		changed, err := s.Retire(name)
		if err == nil && !changed {
			fmt.Fprintf(a.stdout, "%s is retired already\n", name)
			return revocation.ErrUnchanged
		}
		return err
	})
	if err != nil {
		return err
	}
	listed := r.change.Listed(name)
	switch {
	case f.retire && listed:
		fmt.Fprintf(a.stdout, "retired: %s (cluster %s). The name can never be issued again.\n", name, r.cluster.name)
	case f.retire:
		fmt.Fprintf(a.stdout, "retired: %s. The name can never be issued again.\n", name)
	default:
		rev, err := r.cur.RevocationList()
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "revocations v%d: certificates of %s issued before %s are revoked\n", rev.Version, name, e.IssuedBefore.UTC().Format(time.RFC3339))
	}
	r.sayGeneration(from)
	// If the cluster lists the name, its flavor must refuse it too. If that fails, the revocation
	// stays pending, and the cluster's next command tries again.
	if _, err := r.change.Entry(ctx, name, f.retire); err != nil {
		return err
	}
	if err := r.push(ctx, from); err != nil {
		return err
	}
	if !listed {
		return nil
	}
	c := r.cluster
	if f.retire {
		if c.Fleet().OwnDocument(name) {
			fmt.Fprintf(a.stderr, "chalkctl: delete the Machine document of %s (%s); a retired name can't be declared\n", name, c.docs.Display(c.Fleet().DeclaredIn(name)))
		} else {
			fmt.Fprintf(a.stderr, "chalkctl: remove %s from %s; a retired name can't be listed\n", name, c.Fleet().Declaration(name))
		}
		return nil
	}
	if w, ok := pluginOf[flavor.CutoffWarning](a.flavors, c.Fleet().Spec.Flavor); ok {
		d, _ := r.declarations(name)
		if line := w.CutoffWarning(c.name, name, e.IssuedBefore, d); line != "" {
			fmt.Fprintf(a.stderr, "chalkctl: warning: cluster %s (%s): %s\n", c.name, c.Fleet().Spec.Flavor, line)
		}
	}
	return nil
}

func (a *app) nodeUnrevoke(ctx context.Context, f nodeFlags, name string) error {
	r, err := a.openRevocation(ctx, f, "node unrevoke", name)
	if err != nil {
		return err
	}
	defer r.close()
	// Refuse a retired name before raising any fence.
	if r.cur.IsRetired(name) {
		return r.cur.Unrevoke(name)
	}
	if err := r.change.Fence(ctx); err != nil {
		return err
	}
	r.change.RunPending(ctx)
	from, err := r.lists(ctx, func(s *clustersecrets.Secrets) error { return s.Unrevoke(name) })
	if err != nil {
		return err
	}
	rev, err := r.cur.RevocationList()
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "revocations v%d: %s has no cutoff any more\n", rev.Version, name)
	r.sayGeneration(from)
	return r.push(ctx, from)
}

func (a *app) pruneRevocations(ctx context.Context, f nodeFlags) error {
	r, err := a.openRevocation(ctx, f, "node prune-revoked")
	if err != nil {
		return err
	}
	defer r.close()
	if err := r.change.Fence(ctx); err != nil {
		return err
	}
	r.change.RunPending(ctx)
	if p := r.cur.PendingRevocations; r.cluster != nil && len(p) > 0 {
		var names []string
		for _, e := range p {
			names = append(names, e.Name)
		}
		return fmt.Errorf("revocations are pending (cluster %s: %s); prune-revoked drops nothing until their flavor part succeeds, which the cluster's next command tries again", r.cluster.name, strs.And(names))
	}
	var pruned []string
	from, err := r.lists(ctx, func(s *clustersecrets.Secrets) error {
		var err error
		if pruned, err = s.PruneRevocations(time.Now()); err == nil && len(pruned) == 0 {
			return revocation.ErrUnchanged
		}
		return err
	})
	if err != nil {
		return err
	}
	if len(pruned) == 0 {
		fmt.Fprintln(a.stdout, "pruned nothing: every cutoff may still refuse a valid certificate")
		return nil
	}
	rev, err := r.cur.RevocationList()
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "revocations v%d: pruned %s, whose certificates have all expired\n", rev.Version, strs.And(pruned))
	r.sayGeneration(from)
	return r.push(ctx, from)
}

// listChange is a change of the revocation lists. It locks the secrets file for each write only,
// but keeps the run lock of the cluster for the whole command. The lists and the trust generation
// may be written only with the run locks of all clusters in the file, so the file must contain only
// the command's cluster.
type listChange struct {
	a    *app
	file *secretsFile
	// cur is the secrets after the change. creds points to the same secrets.
	cur   *clustersecrets.Secrets
	creds *credentials
	// cluster is the command's cluster and store its run store. Both are nil without cluster files.
	cluster *cluster
	store   *engine.FileStore
	change  *revocation.Change
}

// declarations returns the materials declarations of the node's image in the cluster files.
func (r *listChange) declarations(name string) (*materials.Declarations, error) {
	ct, err := r.cluster.ImageContract(name)
	if err != nil {
		return nil, err
	}
	return ct.Declarations()
}

// openRevocation prepares a change of the revocation lists. It takes the run lock of the cluster in
// the cluster files and reads the secrets file. If another command has the lock, it prints the
// holder and waits.
//
// It refuses secrets from standard input, because the change could not be written back. It also
// refuses a secrets file of another cluster, and a node name that belongs to another cluster.
func (a *app) openRevocation(ctx context.Context, f nodeFlags, what string, names ...string) (_ *listChange, err error) {
	path, err := a.secretsPath(ctx, f.Secrets)
	if err != nil {
		return nil, err
	}
	if path == "-" {
		return nil, errors.New("the secrets file from standard input can't be written back with the changed lists; name the file with --secrets")
	}
	docs, err := a.loadDocuments(ctx, f.ClusterFlags)
	if err != nil {
		return nil, err
	}
	r := &listChange{a: a}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	if docs != nil {
		fc, err := chooseCluster(docs, f.ClusterFlags, names)
		if err != nil {
			return nil, err
		}
		c := a.clusterOf(ctx, docs, fc)
		name := runsName(c)
		if r.store, err = a.openRunsWait(ctx, f.NodeFlags, name, runsHolder(what), func(holder string) {
			fmt.Fprintf(a.stdout, "waiting for the run of %s (%s)\n", name, holder)
		}); err != nil {
			return nil, err
		}
		r.cluster = c
	}
	if r.file, err = a.openSecretsPerWrite(ctx, f.Secrets, changeFlags{}); err != nil {
		return nil, err
	}
	if r.cluster != nil {
		if err := r.file.secrets.CheckCluster(r.cluster.name); err != nil {
			return nil, err
		}
	}
	if r.creds, err = secretCredentials(r.file.secrets); err != nil {
		return nil, err
	}
	r.creds.secretsName = filepath.Base(r.file.path)
	r.cur = r.creds.secrets
	r.change = &revocation.Change{Secrets: r.cur, Update: r.update}
	if r.cluster != nil {
		addresses, err := f.addresses(r.cluster, "")
		if err != nil {
			return nil, err
		}
		s := nodeSet{cluster: r.cluster, creds: r.creds, addresses: addresses, release: a.releases}
		r.change.Setup, r.change.Store = a.setup(s, flavor.SecretsFlags{}), r.store
	}
	return r, nil
}

// close releases the run lock and closes the secrets file.
func (r *listChange) close() {
	if r.store != nil {
		r.store.Close()
	}
	if r.file != nil {
		r.file.Close()
	}
}

// update applies change to the current secrets file and returns the result. If change returns
// revocation.ErrUnchanged, update returns the secrets it read, together with that error.
func (r *listChange) update(ctx context.Context, change func(*clustersecrets.Secrets) error) (clustersecrets.Secrets, error) {
	unchanged := false
	s, err := r.a.updateSecretsFile(ctx, r.file, func(s *clustersecrets.Secrets) error {
		err := change(s)
		if errors.Is(err, revocation.ErrUnchanged) {
			unchanged = true
			return errUnchanged
		}
		return err
	})
	if err == nil && unchanged {
		return s, revocation.ErrUnchanged
	}
	return s, err
}

// lists applies change to the revocation lists in the secrets file and returns the trust generation
// from before. If change leaves the lists as they are, nothing is written.
func (r *listChange) lists(ctx context.Context, change func(*clustersecrets.Secrets) error) (uint64, error) {
	from, err := r.change.Lists(ctx, change)
	if errors.Is(err, revocation.ErrUnchanged) {
		err = nil
	}
	return from, err
}

// sayGeneration prints how the trust generation changed.
func (r *listChange) sayGeneration(from uint64) {
	if to := r.cur.TrustGeneration; to != from {
		fmt.Fprintf(r.a.stdout, "trust generation %d → %d\n", from, to)
	}
}

// push sends the new trust bundle to every node of the cluster if the trust generation is no longer
// from, and prints the result. It asks every node, and then returns an error if a push failed or a
// node refused the bundle. Without cluster files nothing is pushed, and the nodes get the lists
// with their next delivery.
func (r *listChange) push(ctx context.Context, from uint64) error {
	if r.cur.TrustGeneration == from {
		return nil
	}
	if r.change.Setup == nil {
		fmt.Fprintln(r.a.stdout, "no cluster files name the nodes; they get the lists with their next delivery")
		return nil
	}
	rep, err := r.change.Push(ctx, from)
	r.a.sayPushed(rep)
	return err
}
