package chalkctl

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/pflag"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/flavor"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// rolloutQuorumWait is how long a run retries a flavor's gates, limited by the run's --timeout. An
// example is waiting for etcd to keep its quorum before a control plane reboots or gets a new API
// server. Tests lower it.
var rolloutQuorumWait = time.Minute

// printer prints lines to w. It is safe to use from several goroutines of a run.
type printer struct {
	mu sync.Mutex
	w  io.Writer
}

func (p *printer) say(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, format+"\n", args...)
}

// engine returns an orchestration engine for the nodes that s reaches, with chalkctl's flavors and
// timings. Progress goes to out and warnings to standard error.
func (a *app) engine(s nodeSet, front engine.FrontEnd, out *printer) *engine.Engine {
	generation, secrets := s.creds.trustGeneration()
	return &engine.Engine{
		Nodes: s, Flavors: a.sdk, Executor: a.executor, FrontEnd: front,
		Say: out.say,
		Warn: func(format string, args ...any) {
			fmt.Fprintf(a.stderr, "chalkctl: warning: "+format+"\n", args...)
		},
		Dial: func(_ context.Context, name string) (*client.Conn, error) {
			t, err := s.target(name)
			if err != nil {
				return nil, err
			}
			conn, err := dialInstalled(t)
			if err != nil {
				return nil, flavor.Named(name, err)
			}
			return conn, nil
		},
		Poll: a.poll(), Grace: a.unhealthyGrace, GateWait: rolloutQuorumWait, TrialEnd: trialEnd,
		Renewer: s.renewer(), TrustGeneration: generation, Secrets: secrets, Trust: s.catchUpTrust(),
	}
}

// catchUpTrust returns the trust bundle for nodes that report an older trust generation than the
// secrets file.
func (s nodeSet) catchUpTrust() *nodev1.TrustBundle { return s.setup().CatchUpTrust() }

// renewer returns what a run uses to renew node certificates in their renewal window, from the
// cluster's node issuer. It is nil when the run renews none, see runsetup.Setup.Renews.
func (s nodeSet) renewer() engine.Renewer {
	if !s.setup().Renews() {
		return nil
	}
	return nodeRenewer{s: s}
}

// nodeRenewer issues node certificates from the cluster's node issuer through runsetup.Renewer.
type nodeRenewer struct {
	s nodeSet
	// ignoreRevoked skips the renewal of a revoked node, for a run with --ignore-revoked. Without
	// it, the run fails that node.
	ignoreRevoked bool
}

func (r nodeRenewer) Renew(ctx context.Context, node string) ([]byte, []byte, *x509.Certificate, error) {
	return runsetup.Renewer{Setup: r.s.setup(), IgnoreRevoked: r.ignoreRevoked}.Renew(ctx, node)
}

// setup returns the run setup of the cluster that s reaches. It prints progress to standard output,
// and notes and warnings to standard error. When a pending revocation succeeds, it is removed from
// the secrets file of sf.
func (a *app) setup(s nodeSet, sf flavor.SecretsFlags) *runsetup.Setup {
	st := s.setup()
	st.Executor = a.executor
	st.Output = runsetup.Output{
		Say:  func(format string, args ...any) { fmt.Fprintf(a.stdout, format+"\n", args...) },
		Note: func(format string, args ...any) { fmt.Fprintf(a.stderr, "chalkctl: "+format+"\n", args...) },
		Warn: func(format string, args ...any) { fmt.Fprintf(a.stderr, "chalkctl: warning: "+format+"\n", args...) },
	}
	if st.Secrets != nil {
		st.ClearPending = func(ctx context.Context, names []string) error { return a.clearPending(ctx, sf, s, names) }
	}
	return st
}

// openRun takes the run lock of the cluster that s reaches. what is the command for the lock's
// holder, such as "node reboot". The caller must close the store after the run. It fails if the
// cluster files list a retired node name.
func (a *app) openRun(s nodeSet, f flavor.NodeFlags, what string) (*engine.FileStore, error) {
	if s.creds != nil && s.creds.secrets != nil {
		if err := deliver.RetiredListed(s.cluster.Cluster, *s.creds.secrets); err != nil {
			return nil, err
		}
	}
	return a.openRuns(f, runsName(s.cluster), fmt.Sprintf("chalkctl %s (pid %d)", what, os.Getpid()))
}

// startRun starts the run rec of the engine e under a new fence over every node of the cluster that
// s reaches. store keeps the run's record. A new run prints which unfinished run it replaces; with
// resume, the unfinished run rec is continued.
//
// Once the run has its token, startRun prints what taking the fence found and runs the cluster's
// pending revocations. Revocations that succeed are removed from the secrets file of sf. The
// returned context carries the token.
func (a *app) startRun(ctx context.Context, e *engine.Engine, rec *engine.Record, s nodeSet, sf flavor.SecretsFlags, store *engine.FileStore, what string, resume bool) (context.Context, error) {
	e.Store = store
	var (
		taken engine.Taken
		err   error
	)
	if resume {
		ctx, taken, err = e.Resume(ctx, rec)
	} else {
		if old, _, lerr := store.Load(ctx); lerr == nil && unfinished(old) {
			fmt.Fprintf(a.stderr, "chalkctl: replacing run %s (%s)\n", old.ID, where(old))
		}
		ctx, taken, err = e.Start(ctx, rec)
	}
	if err != nil {
		return ctx, err
	}
	// The holder is only used in messages of other commands that find the lock taken, so an error
	// does not matter.
	_ = store.SetHolder(fmt.Sprintf("chalkctl %s %s (pid %d)", what, e.Record().ID, os.Getpid()))
	a.setup(s, sf).Started(ctx, taken, e.TrustGeneration)
	return ctx, nil
}

// commandLine returns the command line of this process, for a run's record.
func commandLine() string { return "chalkctl " + strings.Join(os.Args[1:], " ") }

// optionFlags are a command's flags for the flavors' engine options: functions that return their
// values by flavor, and the flags' names.
type optionFlags struct {
	values map[string]func() map[string]string
	names  []string
}

// get returns the values of the flavors' engine options, by flavor.
func (o optionFlags) get() engine.Options {
	opts := engine.Options{}
	for name, get := range o.values {
		opts[name] = get()
	}
	return opts
}

// registerOptions registers a command's flags for the flavors' engine options on fs. register is
// the method that adds one flavor's flags, such as flavor.Options.UpgradeOptions.
func (a *app) registerOptions(fs *pflag.FlagSet, register func(flavor.Options, *pflag.FlagSet) func() map[string]string) optionFlags {
	before := map[string]bool{}
	fs.VisitAll(func(f *pflag.Flag) { before[f.Name] = true })
	o := optionFlags{values: map[string]func() map[string]string{}}
	for _, p := range a.flavors {
		if opts, ok := p.(flavor.Options); ok {
			o.values[p.Flavor().Name()] = register(opts, fs)
		}
	}
	fs.VisitAll(func(f *pflag.Flag) {
		if !before[f.Name] {
			o.names = append(o.names, f.Name)
		}
	})
	return o
}

// runFlags are the flags that control a run's orchestration: --allow-disruption, --set,
// --allow-degraded and --max-pause.
type runFlags struct {
	allowDisruption bool
	set             []string
	allowDegraded   string
	maxPause        time.Duration
}

// disruptive adds a hint about --allow-disruption when a run was refused by a disruptive gate.
func disruptive(err error) error {
	if _, ok := errors.AsType[*engine.DisruptionError](err); ok {
		return fmt.Errorf("%w; pass --allow-disruption to go ahead", err)
	}
	return err
}

// runFlagNames are the names of the flags in runFlags. --resume refuses them, because it takes
// their values from the run's record.
var runFlagNames = []string{"allow-disruption", "set", "allow-degraded", "max-pause"}

func (r *runFlags) register(fs *pflag.FlagSet) {
	fs.BoolVar(&r.allowDisruption, "allow-disruption", false, "go ahead where a flavor's gate says the cluster loses availability, such as its quorum while one of few coordinators reboots; the run prints each reason before it starts")
	fs.StringArrayVar(&r.set, "set", nil, "FLAVOR.FLAG=VALUE: set a flag of a flavor's orchestration descriptor, such as --set acmedb.skipVacuum=true; may be repeated")
	fs.StringVar(&r.allowDegraded, "allow-degraded", "", "REASON: start the run although its cluster's health is not OK; the reason goes into the run's record")
	fs.DurationVar(&r.maxPause, "max-pause", engine.DefaultMaxPause, "how long the run may pause for its cluster's health before it stops, paused, for --resume to continue")
}

// given reports whether any flag of runFlags was given. changed reports that for a single flag.
func (r runFlags) given(changed func(string) bool) bool {
	return slices.ContainsFunc(runFlagNames, changed)
}

// values returns the --set values by flavor and flag. A value that does not have the form
// FLAVOR.FLAG=VALUE is an error.
func (r runFlags) values() (engine.Options, error) {
	var set engine.Options
	for _, v := range r.set {
		key, value, ok := strings.Cut(v, "=")
		fl, name, dotted := strings.Cut(key, ".")
		if !ok || !dotted || fl == "" || name == "" {
			return nil, cli.Usagef("--set %s: give FLAVOR.FLAG=VALUE", v)
		}
		if set == nil {
			set = engine.Options{}
		}
		if set[fl] == nil {
			set[fl] = map[string]string{}
		}
		set[fl][name] = value
	}
	return set, nil
}

// apply copies the flags to req. If resumed is set, it copies the values recorded in that run.
func (r runFlags) apply(req *engine.Request, resumed *engine.Record) error {
	if resumed != nil {
		req.AllowDisruption, req.Set, req.AllowDegraded = resumed.Inputs.AllowDisruption, resumed.Inputs.Set, resumed.Inputs.AllowDegraded
		if resumed.Inputs.MaxPause != "" {
			d, err := time.ParseDuration(resumed.Inputs.MaxPause)
			if err != nil {
				return fmt.Errorf("run %s recorded --max-pause %q: %w", resumed.ID, resumed.Inputs.MaxPause, err)
			}
			req.MaxPause = d
		}
		return nil
	}
	if r.maxPause <= 0 {
		return cli.Usagef("--max-pause %v: give a duration above zero", r.maxPause)
	}
	set, err := r.values()
	req.AllowDisruption, req.Set, req.AllowDegraded, req.MaxPause = r.allowDisruption, set, r.allowDegraded, r.maxPause
	return err
}
