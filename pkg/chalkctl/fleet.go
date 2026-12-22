package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// loadDocuments reads the cluster files of --file, or else ./chalkos.yaml, once per command.
// selectContext has already filled --file from the context in effect. It returns nil if there are
// no cluster files.
func (a *app) loadDocuments(ctx context.Context, f flavor.ClusterFlags) (*fleet.Documents, error) {
	path := f.File
	if path == "" {
		switch _, err := os.Stat(fleet.DefaultFile); {
		case errors.Is(err, fs.ErrNotExist):
			if f.Cluster != "" {
				return nil, cli.Usagef("--cluster names a cluster of cluster files; pass --file")
			}
			return nil, nil
		case err != nil:
			return nil, err
		}
		path = fleet.DefaultFile
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if docs, ok := a.documents[abs]; ok {
		return docs, nil
	}
	docs, err := fleet.Load(ctx, path, fleet.Options{Filters: []fleet.Filter{a.sdk.NodeDocuments}, Registry: a.registry})
	if err == nil && a.documents != nil {
		a.documents[abs] = docs
	}
	return docs, err
}

// chosenCluster returns the cluster a command runs on, chosen by chooseCluster without looking at
// nodes. It returns nil without cluster files.
func (a *app) chosenCluster(ctx context.Context, f flavor.ClusterFlags) (*fleet.Cluster, error) {
	docs, err := a.loadDocuments(ctx, f)
	if err != nil || docs == nil {
		return nil, err
	}
	return chooseCluster(docs, f, nil)
}

// chooseCluster returns the cluster a command runs on. This is the one of --cluster, which
// selectContext may have filled from the context, or else the only Cluster in the documents. If
// f.Flavor is set, only clusters of that flavor count. A named node that belongs to a pool of
// another cluster is an error that names that cluster.
func chooseCluster(docs *fleet.Documents, f flavor.ClusterFlags, nodes []string) (*fleet.Cluster, error) {
	name := f.Cluster
	var c *fleet.Cluster
	var err error
	if name != "" {
		if c, err = docs.Cluster(name); err != nil {
			return nil, err
		}
	} else {
		var candidates []*fleet.Cluster
		for _, name := range docs.ClusterNames() {
			if o, _ := docs.Cluster(name); f.Flavor == "" || o.Spec.Flavor == f.Flavor {
				candidates = append(candidates, o)
			}
		}
		switch len(candidates) {
		case 0:
			return nil, fmt.Errorf("the documents hold no Cluster of the flavor %s", f.Flavor)
		case 1:
			c = candidates[0]
		default:
			var names []string
			for _, o := range candidates {
				names = append(names, o.Name())
			}
			return nil, cli.Usagef("the documents hold the clusters %s; name one with --cluster or a context", strs.And(names))
		}
	}
	for _, n := range nodes {
		if other, err := docs.NodeCluster(n); err == nil && other != c {
			return nil, fmt.Errorf("%s is a node of cluster %s, not of %s", n, other.Name(), c.Name())
		}
	}
	return c, nil
}

// clusterSecretsPath returns the absolute path of the Cluster's secrets file, from
// spec.secrets.file.path, or an empty string if there is none. chalkctl can only read files, so
// secrets stored elsewhere are an error.
func clusterSecretsPath(c *fleet.Cluster) (string, error) {
	src := c.Spec.Secrets
	switch {
	case src == nil:
		return "", nil
	case src.SecretRef != nil:
		return "", fmt.Errorf("Cluster %s: spec.secrets.secretRef names a Kubernetes Secret, which only the chalkos controller reads; give chalkctl the secrets file with --secrets", c.Name())
	case src.OpenBao != nil:
		return "", fmt.Errorf("Cluster %s: spec.secrets.openbao names an OpenBao store, which chalkctl does not read; give chalkctl the secrets file with --secrets", c.Name())
	}
	return c.SecretsFile(), nil
}

// unlocked returns the cluster's nodes except those that their pool locks. A run over the whole
// cluster skips locked nodes. For each one, a note on standard error says that naming it would
// include it. what completes that note.
func (a *app) unlocked(c *cluster, what string) []string {
	var nodes []string
	for _, n := range c.NodeNames() {
		if c.Fleet().Pool(n).Spec.Machines[n].Locked {
			fmt.Fprintf(a.stderr, "%s is locked by %s; name it to %s\n", n, c.Fleet().Declaration(n), what)
			continue
		}
		nodes = append(nodes, n)
	}
	return nodes
}

// pickCluster sets f.Cluster to the cluster that chooseCluster picks for the nodes. Every part of
// the command, and the command lines it prints, then use the same cluster. Without cluster files it
// leaves f unchanged.
func (a *app) pickCluster(ctx context.Context, f *flavor.ClusterFlags, nodes []string) error {
	docs, err := a.loadDocuments(ctx, *f)
	if err != nil || docs == nil {
		return err
	}
	c, err := chooseCluster(docs, *f, nodes)
	if err != nil {
		return err
	}
	f.Cluster = c.Name()
	return nil
}

// unlockedNodes returns how many nodes a run without named nodes takes: every unlocked node of the
// cluster chosen by f. It returns 0 without cluster files.
func (a *app) unlockedNodes(ctx context.Context, f flavor.ClusterFlags) (int, error) {
	c, err := a.chosenCluster(ctx, f)
	if err != nil || c == nil {
		return 0, err
	}
	n := 0
	for _, name := range c.NodeNames() {
		if !c.Pool(name).Spec.Machines[name].Locked {
			n++
		}
	}
	return n, nil
}

// rolloutTrial returns how long config is on trial on the nodes when config apply has no --try,
// from their pools' rollout settings. It is 0 without cluster files.
func (c *cluster) rolloutTrial(nodes []string) time.Duration {
	if c.Partial() {
		return 0
	}
	return c.Fleet().RolloutOf(nodes).Trial
}

// rolloutMaxUnavailable returns how many of the nodes an upgrade may take down at once when
// --max-unavailable is not given, from their pools' rollout settings. It is 1 without cluster
// files.
func (c *cluster) rolloutMaxUnavailable(nodes []string) int {
	if c.Partial() {
		return 1
	}
	return c.Fleet().RolloutOf(nodes).MaxUnavailable
}
