package chalkctl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/operation"
	"github.com/chalkos-dev/chalkos/pkg/strs"
)

// standing describes the state of a run. Unless every node is done or untouched, it adds the first
// unfinished node in wave order and its step, for example "failed at w1: ensure-activated".
func standing(rec *engine.Record) string {
	state := strings.ToLower(string(rec.State))
	if rec.State == engine.FencedOut && rec.Reason != "" {
		state += " by " + rec.Reason
	}
	for _, st := range rec.Plan {
		for _, wave := range st.Waves {
			for _, name := range wave {
				if nr := st.Nodes[name]; nr != nil && nr.State != engine.Done && nr.State != engine.Pending {
					return fmt.Sprintf("%s at %s: %s", state, name, cmp.Or(nr.Step, strings.ToLower(string(nr.State))))
				}
			}
		}
	}
	return state
}

// where returns a run's kind and state, for example "upgrade, failed at w1: ensure-activated".
func where(rec *engine.Record) string { return string(rec.Kind) + ", " + standing(rec) }

// unfinished reports whether a run neither succeeded nor stopped at its --until. status shows such
// a run, and a new run says that it replaces it.
func unfinished(rec *engine.Record) bool {
	return rec.Unfinished() && (rec.State != engine.Stopped || rec.Reason != "until")
}

// runEnded returns the error for a run of e that ended with err. If the run failed or stopped, it
// adds how to continue:
//
//   - Normally this is the command that resumes the run.
//   - If the run used a flag that its record does not keep, it is the run's own command, which
//     makes a new plan from what the nodes report.
//
// For a failed run it also gives the runs describe command that shows the trail. A run stopped at
// once, instead of at a safe point, also lists what it left open. If another run took over, the
// error is a fencedRun, for which fencedOut finds the record. A run that never started returns only
// err.
func (a *app) runEnded(err error, e *engine.Engine, s nodeSet, f flavor.NodeFlags, what string) error {
	if err == nil {
		return nil
	}
	err = disruptive(err)
	rec := e.Record()
	describe := describeCommand(runsName(s.cluster), f)
	if _, fenced := engine.Fenced(err); fenced && rec != nil {
		return fencedRun{err: err, describe: describe}
	}
	if rec == nil {
		return err
	}
	if stopped, ok := errors.AsType[*engine.StoppedError](err); ok {
		if len(rec.Inputs.Flags) > 0 {
			return &cli.Exit{Status: 1, Err: fmt.Errorf("%w; it used %s, which --resume does not keep; continue with: %s", stopped, strings.Join(rec.Inputs.Flags, " and "), rec.Inputs.Command)}
		}
		return &cli.Exit{Status: 1, Err: fmt.Errorf("%w; resume with: %s", stopped, resumeCommand(what, f))}
	}
	if paused, ok := errors.AsType[*engine.PausedError](err); ok {
		if len(rec.Inputs.Flags) > 0 {
			return &cli.Exit{Status: 1, Err: fmt.Errorf("%w; it used %s, which --resume does not keep; continue with: %s", paused, strings.Join(rec.Inputs.Flags, " and "), rec.Inputs.Command)}
		}
		return &cli.Exit{Status: 1, Err: fmt.Errorf("%w; resume with: %s", paused, resumeCommand(what, f))}
	}
	// After a rollback of the trial, the nodes run the previous config and there is nothing to
	// resume.
	if rec.State == engine.RolledBack {
		return &cli.Exit{Status: 1, Err: err}
	}
	errs := []error{err}
	if rec.State == engine.Stopped && rec.Reason == "requested" && len(rec.Open) > 0 {
		errs = append(errs, fmt.Errorf("stopped now; open on %s", strings.Join(rec.Open, "; ")))
	}
	if len(rec.Inputs.Flags) > 0 {
		errs = append(errs, fmt.Errorf("run %s %s; it used %s, which --resume does not keep, so %s continues it; %s shows its trail", rec.ID, standing(rec), strings.Join(rec.Inputs.Flags, " and "), rec.Inputs.Command, describe))
	} else {
		errs = append(errs, fmt.Errorf("run %s %s; %s continues it, %s shows its trail", rec.ID, standing(rec), resumeCommand(what, f), describe))
	}
	return &cli.Exit{Status: 1, Err: errors.Join(errs...)}
}

// fencedRun is the error of an engine run that another run took over. describe is the runs describe
// command that shows its record.
type fencedRun struct {
	err      error
	describe string
}

func (f fencedRun) Error() string { return f.err.Error() }
func (f fencedRun) Unwrap() error { return f.err }

// resumeCommand returns the command line that resumes a run of chalkctl <what> with the flags f. It
// repeats the cluster files, cluster, credentials and run directory, so that the run's record is
// found. It also repeats the addresses, because the cluster files may not have an address for every
// node.
func resumeCommand(what string, f flavor.NodeFlags) string {
	pairs := []string{"--file", f.File, "--cluster", f.Cluster, "--secrets", f.Secrets.Path, "--client", f.Client, "--runs-dir", f.RunsDir}
	for _, v := range f.Address.Values() {
		pairs = append(pairs, "--address", v)
	}
	return withFlags("chalkctl "+what+" --resume", pairs)
}

// describeCommand returns the runs describe command that shows the record of a run with the flags
// f. It repeats the secrets file and run directory, so that the record is found.
func describeCommand(cluster string, f flavor.NodeFlags) string {
	return withFlags("chalkctl runs describe --cluster "+shellWord(cluster), []string{"--secrets", f.Secrets.Path, "--runs-dir", f.RunsDir})
}

// withFlags appends flags to cmd. pairs alternates flag names and values, and flags with an empty
// value are left out.
func withFlags(cmd string, pairs []string) string {
	words := []string{cmd}
	for pair := range slices.Chunk(pairs, 2) {
		if pair[1] != "" {
			words = append(words, pair[0], shellWord(pair[1]))
		}
	}
	return strings.Join(words, " ")
}

// plainWord matches words that need no shell quoting.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// shellWord quotes s for a shell if it needs quoting.
func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// kindCommands maps each kind of run to the chalkctl command that runs it, for use in messages.
var kindCommands = map[engine.Kind]string{
	engine.KindUpgrade:  "upgrade",
	engine.KindRollback: "upgrade --rollback",
	engine.KindReboot:   "node reboot",
	engine.KindDeliver:  "config apply",
}

// resumable takes the run lock of the cluster in s and loads the unfinished run that chalkctl
// <what> --resume continues. The run's kind must be one of kinds. Flags in refused would change the
// run's recorded inputs, so resumable fails if changed reports that one was given. The caller must
// close the store after the run.
func (a *app) resumable(s nodeSet, f flavor.NodeFlags, what string, kinds []engine.Kind, changed func(string) bool, refused ...string) (*engine.FileStore, *engine.Record, error) {
	store, err := a.openRun(s, f, what+" --resume")
	if err != nil {
		return nil, nil, err
	}
	rec, err := a.resumed(store, s, what, kinds, changed, refused)
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	return store, rec, nil
}

// resumed returns the run in store that resumable continues, after the checks described there.
func (a *app) resumed(store *engine.FileStore, s nodeSet, what string, kinds []engine.Kind, changed func(string) bool, refused []string) (*engine.Record, error) {
	name := runsName(s.cluster)
	path := filepath.Join(store.Dir(), name+".json")
	rec, _, err := store.Load(context.Background())
	switch {
	case err != nil:
		return nil, err
	case rec == nil || rec.ID == "":
		return nil, fmt.Errorf("no run of %s in %s", name, path)
	case !rec.Unfinished():
		return nil, fmt.Errorf("no unfinished run of %s in %s; the last one, %s, succeeded", name, path, rec.ID)
	case !slices.Contains(kinds, rec.Kind):
		// Disruptions are run by the chalkos controller, not by chalkctl.
		owner := "chalkctl " + kindCommands[rec.Kind] + "'s"
		if rec.Kind == engine.KindDisrupt {
			owner = "the chalkos controller's disruption"
		}
		return nil, fmt.Errorf("the unfinished run %s of %s is %s, which chalkctl %s --resume does not continue", rec.ID, name, owner, what)
	case !unfinished(rec):
		// The run reached its --until, so there is nothing left to resume. status and new runs
		// treat it the same way.
		confirm := ""
		if rec.Kind == engine.KindDeliver {
			confirm = "chalkctl config confirm keeps a trial it left open, and "
		}
		return nil, fmt.Errorf("run %s stopped at its --until; %schalkctl %s without --resume takes the nodes on", rec.ID, confirm, kindCommands[rec.Kind])
	case len(rec.Inputs.Flags) > 0:
		return nil, fmt.Errorf("run %s used %s; rerun it without --resume", rec.ID, strings.Join(rec.Inputs.Flags, " and "))
	}
	for _, flag := range refused {
		if !changed(flag) {
			continue
		}
		if images := recordedImages(rec); flag == "image" && images != "" {
			return nil, fmt.Errorf("--resume continues %s with the image it recorded (%s); --image goes without it", rec.ID, images)
		}
		return nil, fmt.Errorf("--resume continues %s with the inputs it recorded; --%s goes without it", rec.ID, flag)
	}
	return rec, nil
}

// recordedImages lists the images a run recorded.
func recordedImages(rec *engine.Record) string {
	return strings.Join(slices.Sorted(maps.Keys(rec.Inputs.Images)), ", ")
}

// recordedTimeout returns the run's recorded --timeout. It returns timeout instead if the command
// sets --timeout or the record has none.
func recordedTimeout(rec *engine.Record, changed func(string) bool, timeout time.Duration) time.Duration {
	if changed("timeout") {
		return timeout
	}
	if d, err := time.ParseDuration(rec.Inputs.Timeout); err == nil {
		return d
	}
	return timeout
}

// sameNodes fails if the nodes given with --resume differ from the recorded ones, including their
// order.
func sameNodes(rec *engine.Record, what string, named []string) error {
	if slices.Equal(named, rec.Inputs.Nodes) {
		return nil
	}
	return cli.Usagef("--resume continues %s, which ran chalkctl %s %s; name the same nodes", rec.ID, what, strings.Join(rec.Inputs.Nodes, " "))
}

type runsDescribeFlags struct {
	node   nodeFlags
	output flavor.Output
}

func (a *app) runsCommand() *cobra.Command {
	runs := cli.Group(&cobra.Command{Use: "runs", Short: "Show a cluster's run record and the outputs chalkctl tracks", Long: runsLong, Example: runsExample})
	runs.AddCommand(a.runsDescribeCommand(), a.runsOutputsCommand(), a.runsForgetCommand())
	return runs
}

func (a *app) runsDescribeCommand() *cobra.Command {
	var f runsDescribeFlags
	cmd := a.command(&cobra.Command{
		Use:         "describe",
		Short:       "Print a cluster's run record and its trail",
		Long:        runsDescribeLong,
		Example:     runsDescribeExample,
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: flavor.NoCredentials}.Annotations(),
	}, func(a *app, ctx context.Context, _ []string) error { return a.runsDescribe(ctx, f) })
	fs := cmd.Flags()
	f.node.ClusterFlags.Register(fs)
	fs.StringVar(&f.node.Secrets.Path, "secrets", "", "cluster secrets path, beside which the run directory runs/ is")
	f.node.RegisterRuns(fs)
	f.output.Register(fs)
	return cmd
}

// runsDescribe prints the cluster's run record and its trail. With -o json both are printed as
// stored.
func (a *app) runsDescribe(ctx context.Context, f runsDescribeFlags) error {
	// With --cluster no cluster files are needed, because the record is found by the cluster's
	// name.
	name := f.node.Cluster
	if name == "" {
		c, err := a.loadCluster(ctx, f.node.ClusterFlags)
		if err != nil {
			return err
		}
		name = runsName(c)
	}
	rec, dir, err := a.readRecord(f.node.NodeFlags, name)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("no run of %s in %s", name, strings.Join(a.runsDirs(f.node.NodeFlags), " or "))
	}
	trail, warnings, err := engine.ReadTrail(dir, name, rec.ID)
	if err != nil {
		return err
	}
	if f.output.JSON() {
		if trail == nil {
			trail = []engine.TrailEntry{}
		}
		return flavor.WriteJSON(a.stdout, struct {
			Record   *engine.Record      `json:"record"`
			Trail    []engine.TrailEntry `json:"trail"`
			Warnings []string            `json:"warnings,omitempty"`
		}{rec, trail, warnings})
	}
	for _, w := range warnings {
		fmt.Fprintf(a.stderr, "chalkctl: warning: the run's trail: %s\n", w)
	}
	if rec.ID == "" {
		fmt.Fprintf(a.stdout, "no run of %s; its last command took fence %s (%s)\n", name, rec.Fence, cmp.Or(rec.Fence.Executor, "an unnamed executor"))
		a.describeHandover(rec.Handover)
		return nil
	}
	fmt.Fprintf(a.stdout, "run %s (%s by %s, fence %s): %s\n", rec.ID, rec.Kind, rec.Executor, rec.Fence, standing(rec))
	fmt.Fprintf(a.stdout, "started %s, updated %s\n", rec.Started.UTC().Format(time.RFC3339), rec.Updated.UTC().Format(time.RFC3339))
	a.describeHandover(rec.Handover)
	if rec.Inputs.Command != "" {
		fmt.Fprintf(a.stdout, "command: %s\n", rec.Inputs.Command)
	}
	if rec.Policies == nil {
		fmt.Fprintln(a.stdout, "orchestration policy: not recorded")
	}
	for _, fl := range slices.Sorted(maps.Keys(rec.Policies)) {
		fmt.Fprintf(a.stdout, "orchestration policy (%s): %s\n", cmp.Or(fl, "unflavored"), rec.Policies[fl])
	}
	for _, r := range rec.Resumes {
		fmt.Fprintf(a.stdout, "resumed %s by %s, fence %s\n", r.At.UTC().Format(time.RFC3339), r.Executor, r.Fence)
		for _, fl := range slices.Sorted(maps.Keys(r.PreviousPolicies)) {
			fmt.Fprintf(a.stdout, "  previous orchestration policy (%s): %s\n", cmp.Or(fl, "unflavored"), r.PreviousPolicies[fl])
		}
	}
	if rec.Degraded != "" {
		fmt.Fprintf(a.stdout, "started degraded: %s\n", rec.Degraded)
	}
	if h := rec.Health; rec.State == engine.Paused && h != nil {
		fmt.Fprintf(a.stdout, "paused: %s since %s: %s\n", rec.Reason, h.Since.UTC().Format(time.RFC3339), h)
	}
	for _, open := range rec.Open {
		fmt.Fprintf(a.stdout, "open on %s\n", open)
	}
	if rec.Plans > 0 {
		fmt.Fprintf(a.stdout, "planned %s\n", strs.Count(rec.Plans, "time"))
		for i, st := range rec.Plan {
			state := cmp.Or(strings.ToLower(string(st.State)), "pending")
			if st.Skipped != "" {
				state = "skipped: " + st.Skipped
			}
			fmt.Fprintf(a.stdout, "stage %d %s (%s): %s\n", i+1, st.Stage, st.Delivery, state)
		}
	}
	if len(rec.Plan) > 0 {
		w := a.table()
		fmt.Fprintln(w, "NODE\tROLE\tSTATE\tSTEP")
		var failed []string
		for _, st := range rec.Plan {
			for _, wave := range st.Waves {
				for _, node := range wave {
					nr := st.Nodes[node]
					if nr == nil {
						continue
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", node, cmp.Or(nr.Role, "-"), nr.State, cmp.Or(nr.Step, "-"))
					if nr.Error != "" {
						// A node's error usually starts with the node's name already.
						failed = append(failed, node+": "+strings.TrimPrefix(nr.Error, node+": "))
					}
				}
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
		for _, line := range failed {
			fmt.Fprintln(a.stdout, line)
		}
	}
	fmt.Fprintln(a.stdout, "trail:")
	for _, entry := range trail {
		fmt.Fprintf(a.stdout, "  %s  %s\n", entry.Time.UTC().Format(time.RFC3339), entry.Line)
	}
	return nil
}

type runsOutputsFlags struct {
	node   nodeFlags
	output flavor.Output
}

func (a *app) runsOutputsCommand() *cobra.Command {
	var f runsOutputsFlags
	cmd := a.command(&cobra.Command{
		Use:         "outputs",
		Short:       "List the outputs of flavor operations chalkctl tracks, and whether a rotation made them stale",
		Long:        runsOutputsLong,
		Example:     runsOutputsExample,
		Args:        cli.NoArgs,
		Annotations: flavor.Meta{Credentials: flavor.SecretsFile}.Annotations(),
	}, func(a *app, ctx context.Context, _ []string) error { return a.runsOutputs(ctx, f) })
	fs := cmd.Flags()
	f.node.ClusterFlags.Register(fs)
	f.node.Secrets.Cluster = &f.node.ClusterFlags
	f.node.Secrets.Register(fs)
	f.node.RegisterRuns(fs)
	f.output.Register(fs)
	return cmd
}

// runsOutputs lists the cluster's outputs record and compares each entry with the secrets file. An
// entry is current, expired, or stale because a material has a newer version. Entries whose files
// no longer exist are dropped first.
func (a *app) runsOutputs(ctx context.Context, f runsOutputsFlags) error {
	c, err := a.loadCluster(ctx, f.node.ClusterFlags)
	if err != nil {
		return err
	}
	secrets, err := a.loadSecrets(ctx, f.node.Secrets)
	if err != nil {
		return err
	}
	rec, err := a.lockedOutputs(ctx, f.node.NodeFlags, c, "runs outputs", func(rec *outputsRecord) (bool, error) {
		return rec.dropGone(func(format string, args ...any) { fmt.Fprintf(a.stdout, format+"\n", args...) }), nil
	})
	if err != nil {
		return err
	}
	if f.output.JSON() {
		if rec.Outputs == nil {
			rec.Outputs = []outputEntry{}
		}
		return flavor.WriteJSON(a.stdout, rec)
	}
	w := a.table()
	fmt.Fprintln(w, "OUTPUT\tOPERATION\tMATERIALS\tRAN\tEXPIRES\tSTATE")
	for _, e := range rec.Outputs {
		var names []string
		for _, v := range e.Materials {
			names = append(names, v.Name)
		}
		now, err := operation.Versions(secrets, names)
		if err != nil {
			return err
		}
		expires := "-"
		if !e.Expires.IsZero() {
			expires = e.Expires.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", e.id(), e.Operation, strings.Join(names, ","), e.Ran.UTC().Format(time.RFC3339), expires, outputState(e, now))
	}
	return w.Flush()
}

// outputState reports whether an entry is current, expired or stale. For a stale entry it lists the
// changed materials and the value each now issues from.
func outputState(e outputEntry, now []operation.MaterialVersion) string {
	if !e.Expires.IsZero() && !time.Now().Before(e.Expires) {
		return "expired"
	}
	changed := operation.Changed(e.Materials, now)
	if len(changed) == 0 {
		return "current"
	}
	var parts []string
	for _, v := range now {
		if slices.Contains(changed, v.Name) {
			parts = append(parts, fmt.Sprintf("%s issues from %s now", v.Name, v.Issuer))
		}
	}
	return "stale: " + strings.Join(parts, "; ")
}

type runsForgetFlags struct{ node nodeFlags }

func (a *app) runsForgetCommand() *cobra.Command {
	var f runsForgetFlags
	cmd := a.command(&cobra.Command{
		Use:         "forget <file>...",
		Short:       "Stop tracking outputs chalkctl wrote to files",
		Long:        runsForgetLong,
		Example:     runsForgetExample,
		Args:        cli.MinimumNArgs(1),
		Annotations: flavor.Meta{Credentials: flavor.NoCredentials}.Annotations(),
	}, func(a *app, ctx context.Context, files []string) error { return a.runsForget(ctx, f, files) })
	fs := cmd.Flags()
	f.node.ClusterFlags.Register(fs)
	fs.StringVar(&f.node.Secrets.Path, "secrets", "", "cluster secrets path, beside which the run directory runs/ is")
	f.node.RegisterRuns(fs)
	return cmd
}

// runsForget drops the entries that wrote the given files. If no entry wrote one of them, it fails
// and drops nothing.
func (a *app) runsForget(ctx context.Context, f runsForgetFlags, files []string) error {
	c, err := a.loadCluster(ctx, f.node.ClusterFlags)
	if err != nil {
		return err
	}
	var forgotten []string
	_, err = a.lockedOutputs(ctx, f.node.NodeFlags, c, "runs forget", func(rec *outputsRecord) (bool, error) {
		for _, p := range files {
			abs, err := filepath.Abs(p)
			if err != nil {
				return false, err
			}
			gone := rec.forget(abs)
			if len(gone) == 0 {
				return false, fmt.Errorf("%s tracks no output written to %s", rec.path, abs)
			}
			for _, e := range gone {
				forgotten = append(forgotten, fmt.Sprintf("forgot %s %s", e.Operation, abs))
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	for _, line := range forgotten {
		fmt.Fprintln(a.stdout, line)
	}
	return nil
}

// lockedOutputs waits for the cluster's run lock and reads the outputs record under it. It then
// calls change, and saves the record if change reports that it changed something.
func (a *app) lockedOutputs(ctx context.Context, f flavor.NodeFlags, c *cluster, what string, change func(*outputsRecord) (bool, error)) (*outputsRecord, error) {
	store, err := a.openRunsWait(ctx, f, runsName(c), runsHolder(what), func(holder string) {
		fmt.Fprintf(a.stderr, "waiting for %s to release the cluster's run lock\n", holder)
	})
	if err != nil {
		return nil, err
	}
	defer store.Close()
	rec, err := readOutputs(store.Dir(), runsName(c))
	if err != nil {
		return nil, err
	}
	changed, err := change(rec)
	if err != nil || !changed {
		return rec, err
	}
	return rec, rec.save()
}
