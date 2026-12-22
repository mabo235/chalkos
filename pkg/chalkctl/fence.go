package chalkctl

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// exitFenced is chalkctl's exit status (EX_TEMPFAIL) when another run took over the cluster.
const exitFenced = 75

// executorName returns the name of this chalkctl process on the nodes, such as
// "chalkctl/alice@x1#3f9a": the user, the host and a random suffix. It is "chalkctl#3f9a" when the
// user or the host is unknown.
//
// The suffix distinguishes two commands of the same user on the same host. A node accepts a token
// equal to its own only from the executor that sent it first.
func executorName() string {
	var b [2]byte
	rand.Read(b[:])
	suffix := "#" + hex.EncodeToString(b[:])
	u, uerr := user.Current()
	host, herr := os.Hostname()
	if uerr != nil || herr != nil {
		return "chalkctl" + suffix
	}
	return "chalkctl/" + u.Username + "@" + host + suffix
}

// chosenRunsDir returns --runs-dir or $CHALKOSRUNSDIR, or an empty string if neither is set.
func (a *app) chosenRunsDir(f flavor.NodeFlags) string {
	return cmp.Or(f.RunsDir, os.Getenv(flavor.RunsDirEnv))
}

// stateRunsDir returns $XDG_STATE_HOME/chalkos/runs, or ~/.local/state/chalkos/runs without that
// variable.
func (a *app) stateRunsDir() string {
	state := a.stateHome
	if state == "" {
		state = filepath.Join(a.home, ".local", "state")
	}
	return filepath.Join(state, "chalkos", "runs")
}

// runsDirs returns the possible directories of the cluster's run files, in the order a command
// tries them:
//
//  1. If --runs-dir or $CHALKOSRUNSDIR is set, only that directory.
//  2. If the secrets file of --secrets or of the Cluster is a local path, runs/ beside it. The state
//     directory follows, in case chalkctl may not write there.
//  3. Otherwise only the state directory. This applies to secrets from standard input or a provider
//     URI, and to a client file when the Cluster has no secrets file.
func (a *app) runsDirs(f flavor.NodeFlags) []string {
	if dir := a.chosenRunsDir(f); dir != "" {
		return []string{dir}
	}
	path := f.Secrets.Path
	if path == "" {
		// Ignore the error: the command has already loaded its cluster files and would have
		// reported it.
		if c, err := a.chosenCluster(context.Background(), f.ClusterFlags); err == nil && c != nil {
			path, _ = clusterSecretsPath(c)
		}
	}
	if path != "" && path != "-" && !providerPrefix.MatchString(path) {
		return []string{filepath.Join(filepath.Dir(path), "runs"), a.stateRunsDir()}
	}
	return []string{a.stateRunsDir()}
}

// readRecord returns the cluster's record with the newest fence from all run directories of f, and
// the directory it is in. Commands write to the first writable directory, so an earlier directory
// may still have an older record. The record is nil if there is none.
func (a *app) readRecord(f flavor.NodeFlags, cluster string) (*engine.Record, string, error) {
	var (
		newest *engine.Record
		in     string
	)
	for _, dir := range a.runsDirs(f) {
		rec, err := engine.ReadRecord(dir, cluster)
		if err != nil {
			return nil, "", err
		}
		if rec != nil && (newest == nil || rec.Fence.Generation > newest.Fence.Generation) {
			newest, in = rec, dir
		}
	}
	return newest, in, nil
}

// openRuns opens the cluster's run files in the first run directory of f that chalkctl can write
// to, and takes the run lock. It refuses a cluster that the chalkos controller runs, unless f has
// --take-over. An *engine.LockedError contains the path of the lock file.
func (a *app) openRuns(f flavor.NodeFlags, cluster, holder string) (*engine.FileStore, error) {
	store, err := a.openRunStore(f, cluster, holder)
	if err != nil {
		return nil, err
	}
	return a.handoverChecked(store, f, cluster)
}

// openRunStore opens the cluster's run files in the first run directory of f that chalkctl can
// write to, and takes the run lock. An *engine.LockedError contains the path of the lock file. It
// does not check the handover; chalkctl cluster import does that itself.
func (a *app) openRunStore(f flavor.NodeFlags, cluster, holder string) (*engine.FileStore, error) {
	var failed []string
	for _, dir := range a.runsDirs(f) {
		store, err := engine.OpenFileStore(dir, cluster, holder)
		if err == nil || !unwritable(err) || a.chosenRunsDir(f) != "" {
			return store, err
		}
		failed = append(failed, err.Error())
	}
	return nil, fmt.Errorf("chalkctl may write to no run directory (%s); name one with --runs-dir or $%s", strings.Join(failed, "; "), flavor.RunsDirEnv)
}

// unwritable reports whether err means that chalkctl may not write to a directory or file.
func unwritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// runsName returns the name of the cluster's run files: the cluster's name, or "default" without
// cluster files.
func runsName(c *cluster) string { return cmp.Or(c.name, "default") }

// fencing is a command's run lock and the token it took.
type fencing struct {
	store *engine.FileStore
	taken engine.Taken
}

// Close releases the run lock.
func (f *fencing) Close() {
	if f != nil {
		f.store.Close()
	}
}

// fence takes the run lock of the cluster that s reaches, and a token newer than every fence on the
// nodes in read. It raises the nodes in raise to that token and returns a context that carries it.
// If another executor raised a node's fence, a note on standard error says so.
//
// what is the command shown in the lock, such as "config apply". The caller must close the fencing
// when the command ends.
func (a *app) fence(ctx context.Context, s nodeSet, f flavor.NodeFlags, what string, read, raise []string) (context.Context, *fencing, error) {
	store, err := a.openRuns(f, runsName(s.cluster), runsHolder(what))
	if err != nil {
		return ctx, nil, err
	}
	return a.fenceWith(ctx, store, s, read, raise)
}

// runsHolder returns what a command writes into the run lock it holds, such as "chalkctl config
// apply (pid 2)".
func runsHolder(what string) string { return fmt.Sprintf("chalkctl %s (pid %d)", what, os.Getpid()) }

// openRunsWait is openRuns, but waits while another command holds the run lock. When it has to
// wait, it calls waiting with the holder from the lock file.
func (a *app) openRunsWait(ctx context.Context, f flavor.NodeFlags, cluster, holder string, waiting func(holder string)) (*engine.FileStore, error) {
	store, err := a.openRunStoreWait(ctx, f, cluster, holder, waiting)
	if err != nil {
		return nil, err
	}
	return a.handoverChecked(store, f, cluster)
}

// openRunStoreWait is openRunStore, but waits for the run lock like openRunsWait. It does not check
// the handover.
func (a *app) openRunStoreWait(ctx context.Context, f flavor.NodeFlags, cluster, holder string, waiting func(holder string)) (*engine.FileStore, error) {
	var failed []string
	for _, dir := range a.runsDirs(f) {
		store, err := engine.OpenFileStoreWait(ctx, dir, cluster, holder, waiting)
		if err == nil || !unwritable(err) || a.chosenRunsDir(f) != "" {
			return store, err
		}
		failed = append(failed, err.Error())
	}
	return nil, fmt.Errorf("chalkctl may write to no run directory (%s); name one with --runs-dir or $%s", strings.Join(failed, "; "), flavor.RunsDirEnv)
}

// fenceWith is fence for a run store that is already open. It closes the store on failure.
func (a *app) fenceWith(ctx context.Context, store *engine.FileStore, s nodeSet, read, raise []string) (context.Context, *fencing, error) {
	ctx, taken, err := a.setup(s, flavor.SecretsFlags{}).Fence(ctx, store, read, raise)
	if err != nil {
		store.Close()
		return ctx, nil, err
	}
	return ctx, &fencing{store: store, taken: taken}, nil
}

// oneOff is fence for a command that calls only the named nodes. It raises no nodes, because the
// command's own calls carry the token.
func (a *app) oneOff(ctx context.Context, s nodeSet, f flavor.NodeFlags, what string, names ...string) (context.Context, *fencing, error) {
	return a.fence(ctx, s, f, what, names, nil)
}

// runFence is fence for a run: it reads and raises every node of the cluster.
func (a *app) runFence(ctx context.Context, s nodeSet, f flavor.NodeFlags, what string) (context.Context, *fencing, error) {
	all := s.names()
	return a.fence(ctx, s, f, what, all, all)
}

// fencedOut handles the error of a command that a node refused because another executor has a newer
// token. It adds a line that says so and sets exit status 75. For an engine run it also adds the
// runs describe command that shows the run's own record, even if the newer token belongs to another
// cluster.
func fencedOut(err error) error {
	accepted, ok := engine.Fenced(err)
	if !ok {
		return err
	}
	took := fmt.Errorf("another run took over this cluster (fence %s); this run sent nothing else", accepted)
	if run, ok := errors.AsType[fencedRun](err); ok {
		took = fmt.Errorf("%w.\n  %s shows what it did", took, run.describe)
	}
	return &cli.Exit{Status: exitFenced, Err: errors.Join(err, took)}
}
