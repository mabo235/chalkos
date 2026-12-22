// Package daemon is the chalkd program, the node agent. It serves the node API on port 50000 and
// applies the node's config at boot. Programs call Main with the flavors they are built with;
// cmd/chalkd passes chalkos's own.
package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/units"
	"github.com/chalkos-dev/chalkos/pkg/cli"
	"github.com/chalkos-dev/chalkos/pkg/containerinit"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	imageflavor "github.com/chalkos-dev/chalkos/pkg/flavor"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/nodeconfig"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// Main runs chalkd and exits with its status.
func Main() {
	log.SetFlags(0)
	log.SetPrefix("chalkd: ")
	os.Exit(chalkd.Execute(daemon{}.newCommand()))
}

// daemon has chalkd's commands as methods.
type daemon struct{}

// imageFlavor returns the flavor from the image's flavor file, or imageflavor.None for an image
// without a flavor.
func imageFlavor() (string, error) {
	return imageflavor.Read(imageflavor.File)
}

// newCommand returns chalkd's command tree, with only its own commands.
func (d daemon) newCommand() *cobra.Command {
	cmds := []*cobra.Command{
		{
			Use:   "serve",
			Short: "Serve the node API",
			Args:  cli.NoArgs,
			RunE:  func(*cobra.Command, []string) error { return d.serve() },
		},
		{
			Use:   "load-config",
			Short: "Apply the config recorded on STATE",
			Long: "Apply the config recorded on STATE: its identity and documents, after ending a config's trial\n" +
				"that is still open.",
			Args: cli.NoArgs,
			RunE: func(*cobra.Command, []string) error { return d.loadConfig() },
		},
		healthCommand(d.health),
		d.checkCommand(),
		orchestrationCommand(),
		bootstrapCACommand(),
		containerInitCommand(),
	}
	return chalkd.NewCommand(append(cmds, units.Commands(tool.ExecRunner{})...)...)
}

// checkCommand returns the command chalkd check --system <system> --facts <socket>.
func (d daemon) checkCommand() *cobra.Command {
	var system, socket string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Check the config on standard input as an image checks it",
		Long: "Check the config on standard input as the image whose NixOS system is --system checks it, with\n" +
			"the facts the socket --facts serves, and write the result to standard output.",
		Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if system == "" || socket == "" {
				return cli.Usagef("%s takes --system and --facts", cmd.CommandPath())
			}
			return d.checkConfig(system, socket, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&system, "system", "", "NixOS system of the image whose check runs")
	cmd.Flags().StringVar(&socket, "facts", "", "socket that serves the facts of the node")
	_ = cmd.MarkFlagRequired("system")
	_ = cmd.MarkFlagRequired("facts")
	return cmd
}

// checkConfig runs chalkd check. The image with the NixOS system system checks the config on stdin
// and writes the result to stdout. The chalkd of another image runs this in a sandbox before the
// image boots. The facts of the image's flavor come only from the flavors this chalkd is built
// with, because the sandbox's /etc belongs to the running system.
func (d daemon) checkConfig(system, socket string, stdin io.Reader, stdout io.Writer) error {
	dir, err := os.MkdirTemp("", "chalkos-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	node := chalkd.Offline(chalkd.DefaultPaths())
	return node.Check(context.Background(), system, socket, dir, stdin, stdout)
}

// healthArgs are the arguments of chalkd health. They say how long to wait for the boot to become
// healthy, or that systemd stopped such a wait. They also list the units whose failure does not
// count.
type healthArgs struct {
	wait    time.Duration
	stopped bool
	ignore  []string
	require []string
}

// healthCommand returns the command below, which calls run with its arguments:
//
//	chalkd health [--wait SECONDS | --stopped] [--ignore-unit UNIT]... [--require-unit UNIT]...
func healthCommand(run func(healthArgs) error) *cobra.Command {
	var a healthArgs
	cmd := &cobra.Command{
		Use:   "health",
		Short: "Check whether this boot is healthy",
		Long: "Check whether this boot is healthy. With --wait, check until it is, and reboot after an\n" +
			"unhealthy boot of an image the boot loader counts. With --stopped, after a wait ended before it\n" +
			"decided, do as it would have: record the boot, and reboot when that leads on. The failure of a\n" +
			"unit --ignore-unit names does not count. A unit --require-unit names must be active.",
		Args: cli.NoArgs,
		RunE: func(*cobra.Command, []string) error { return run(a) },
	}
	cmd.Flags().Var((*seconds)(&a.wait), "wait", "check until the boot is healthy, for this many seconds at most")
	cmd.Flags().BoolVar(&a.stopped, "stopped", false, "end a wait that systemd stopped before it decided")
	cmd.Flags().StringArrayVar(&a.ignore, "ignore-unit", nil, "unit whose failure does not count; repeat it for more units")
	cmd.Flags().StringArrayVar(&a.require, "require-unit", nil, "unit that must be active; repeat it for more units")
	cmd.MarkFlagsMutuallyExclusive("wait", "stopped")
	return cmd
}

// seconds is a flag value for a positive number of seconds.
type seconds time.Duration

func (s *seconds) String() string { return strconv.Itoa(int(time.Duration(*s) / time.Second)) }
func (s *seconds) Type() string   { return "seconds" }

func (s *seconds) Set(v string) error {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fmt.Errorf("takes a number of seconds, not %q", v)
	}
	*s = seconds(time.Duration(n) * time.Second)
	return nil
}

// loadConfig applies the config recorded on STATE and renders the image's outputs from it. If a
// config is still on trial, the trial ends first and the slot gets the previous config back. If
// that fails, the error is logged and the trial's deadline is set to a time in the past. chalkd
// then rolls the trial back as soon as it starts.
func (d daemon) loadConfig() error {
	loader := nodeconfig.Default()
	if err := chalkd.RestoreTrialAtBoot(chalkd.DefaultPaths().StateDir, loader.Slots); err != nil {
		log.Printf("end the open trial of a config: %v", err)
	}
	var err error
	if loader.Contract, err = contract.Load(contract.DefaultDir, contract.RenderRoot(loader.Render.Root)); err != nil {
		return err
	}
	return loader.Load()
}

// health checks this boot once. With a.wait it checks until the boot is healthy or the time has
// passed. With a.stopped it handles a wait that ended without a decision, which systemd describes
// in $SERVICE_RESULT and $EXIT_STATUS.
func (d daemon) health(a healthArgs) error {
	// Only the health hooks of the image's flavor are used.
	node := chalkd.Offline(chalkd.DefaultPaths())
	var err error
	if node.Flavor, err = imageFlavor(); err != nil {
		return err
	}
	h := chalkd.DefaultHealth()
	h.IgnoreUnits, h.RequireUnits = a.ignore, a.require
	// The flavor's node health hooks run as transient units, as they do when a caller asks chalkd
	// for them. They are set up as part of the checks. A setup error is therefore retried until the
	// wait ends, and then recorded as the reason the boot failed.
	h.NodeHooksAtCheck(node, func() (*orchestration.Bundle, error) {
		b, err := loadBundle(contract.DefaultDir)
		node.HookTable = hookTable(b)
		return b, err
	})
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	switch {
	case a.stopped:
		return h.Stopped(ctx, os.Getenv("SERVICE_RESULT"), os.Getenv("EXIT_STATUS"))
	case a.wait > 0:
		return h.Wait(ctx, a.wait)
	}
	if err := h.Check(ctx); err != nil {
		return fmt.Errorf("not healthy: %w", err)
	}
	log.Print("healthy")
	return nil
}

// credentials has the certificate chalkd serves in its mode and the clients it accepts.
type credentials struct {
	mode nodev1.Mode
	// node is the certificate of normal mode, and maintenance the self-signed one of maintenance
	// mode.
	node        *chalkd.NodeCertificate
	maintenance *tls.Certificate
	// clientCAs returns the CAs that must have issued a client's certificate. If it is nil, any
	// client is accepted.
	clientCAs func() *x509.CertPool
	// bootstrapCAs are the image's bootstrap CAs. Maintenance mode accepts only their clients, or
	// any client if the list is empty.
	bootstrapCAs []*x509.Certificate
}

// getCertificate returns the TLS callback that serves the certificate of the current mode.
func (c credentials) getCertificate() func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c.node != nil {
		return c.node.GetCertificate
	}
	return chalkd.StaticCertificate(c.maintenance)
}

// fingerprint returns the SHA-256 of the certificate being served.
func (c credentials) fingerprint() (string, error) {
	if c.node != nil {
		return c.node.Fingerprint(), nil
	}
	leaf, err := x509.ParseCertificate(c.maintenance.Certificate[0])
	if err != nil {
		return "", err
	}
	return pki.Fingerprint(leaf.Raw), nil
}

// loadCredentials picks the mode. An installed node serves its node certificate and requires
// clients of the cluster CA on STATE. Otherwise chalkd serves a new self-signed certificate and
// requires clients of the bootstrap CAs at bootstrapCA, if the image has any. If chalkd cannot tell
// whether the node is installed, it returns an error and does not fall back to maintenance mode.
func loadCredentials(stateDir, bootstrapCA, runDir string, now time.Time) (credentials, error) {
	installed, err := installstate.Installed(stateDir)
	if err != nil {
		return credentials{}, fmt.Errorf("tell whether the node is installed: %w", err)
	}
	if installed {
		dir := filepath.Join(stateDir, installstate.Dir)
		node, err := chalkd.LoadNodeCertificate(dir)
		if err != nil {
			return credentials{}, err
		}
		return credentials{mode: nodev1.Mode_MODE_NORMAL, node: node, clientCAs: node.ClientCAs}, nil
	}

	cert, err := maintenanceCertificate(runDir, now)
	if err != nil {
		return credentials{}, err
	}
	c := credentials{mode: nodev1.Mode_MODE_MAINTENANCE, maintenance: &cert}
	if bundle, err := os.ReadFile(bootstrapCA); err == nil {
		if c.bootstrapCAs, err = readBootstrapCAs(bootstrapCA, bundle); err != nil {
			return credentials{}, err
		}
		pool := x509.NewCertPool()
		for _, ca := range c.bootstrapCAs {
			pool.AddCert(ca)
		}
		c.clientCAs = chalkd.StaticCAs(pool)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return credentials{}, err
	}
	return c, nil
}

// readBootstrapCAs decodes bundle, the content of the bootstrap CA file at path. The file may
// contain only CA certificates. chalkd and the image's build both read it with this function.
func readBootstrapCAs(path string, bundle []byte) ([]*x509.Certificate, error) {
	cas, err := pki.ParseCABundle(string(bundle))
	if err != nil {
		return nil, fmt.Errorf("the Bootstrap CA %s: %w", path, err)
	}
	return cas, nil
}

// containerInitCommand returns the command chalkd container-init, the entry point of a container
// image.
func containerInitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "container-init",
		Short: "Set up a container of the container platform and run systemd in it, as its PID 1",
		Args:  cli.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return containerinit.Run() },
	}
}

// bootstrapCACommand returns the command chalkd bootstrap-ca check FILE. An image's build runs it
// on the file in the option bootstrapCA. A file that chalkd would refuse at every boot then fails
// the build.
func bootstrapCACommand() *cobra.Command {
	group := cli.Group(&cobra.Command{Use: "bootstrap-ca", Short: "Check the Bootstrap CA an image carries"})
	group.AddCommand(&cobra.Command{
		Use:   "check FILE",
		Short: "Check that a file holds CA certificates alone, as chalkd reads the image's Bootstrap CA",
		Args:  cli.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bundle, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			if _, err := readBootstrapCAs(args[0], bundle); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), err)
				return cli.Status(1)
			}
			return nil
		},
	})
	return group
}

// modeLine returns the line chalkd logs at start. It has the mode, the clients maintenance mode
// accepts, and the certificate's fingerprint, which chalklab reads from the console.
func modeLine(c credentials, fingerprint string) string {
	if c.mode == nodev1.Mode_MODE_NORMAL {
		return "normal mode; certificate fingerprint " + fingerprint
	}
	if len(c.bootstrapCAs) == 0 {
		return "maintenance mode, accepting any client; certificate fingerprint " + fingerprint
	}
	names := make([]string, len(c.bootstrapCAs))
	for i, ca := range c.bootstrapCAs {
		names[i] = fmt.Sprintf("%s (%s)", ca.Subject.CommonName, pki.Fingerprint(ca.Raw)[:8])
	}
	what := "the Bootstrap CA"
	if len(names) > 1 {
		what = "the Bootstrap CAs"
	}
	return fmt.Sprintf("maintenance mode, accepting installers of %s %s; certificate fingerprint %s", what, strings.Join(names, ", "), fingerprint)
}

// maintenanceCertificate returns the self-signed certificate of maintenance mode. A restarted
// chalkd reuses it, so a fingerprint pinned by an operator stays valid. runDir is on tmpfs, so a
// reboot creates a new one. A pair that is missing, damaged or expired is replaced.
func maintenanceCertificate(runDir string, now time.Time) (tls.Certificate, error) {
	certPath := filepath.Join(runDir, "maintenance.crt")
	keyPath := filepath.Join(runDir, "maintenance.key")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && cert.Leaf != nil &&
		now.After(cert.Leaf.NotBefore) && now.Before(cert.Leaf.NotAfter) {
		return cert, nil
	}

	hostname, _ := os.Hostname()
	self, err := pki.SelfSigned(hostname, now)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair([]byte(self.Certificate), []byte(self.Key))
	if err != nil {
		return tls.Certificate{}, err
	}
	// A crash between the two writes leaves a pair that does not match. The next start replaces it.
	if err := atomicfile.WriteFile(keyPath, []byte(self.Key), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := atomicfile.WriteFile(certPath, []byte(self.Certificate), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return cert, nil
}

// renewOnApplyConfig reports whether chalkd renews its certificate after each config. Only the
// chalklab test image sets this. chalkd logs it, so that a node using it by mistake can be noticed.
func renewOnApplyConfig(getenv func(string) string) bool {
	if getenv("CHALKD_TEST_RENEW_ON_APPLY_CONFIG") != "1" {
		return false
	}
	log.Print("test image: renewing the certificates after each ApplyConfig")
	return true
}

// healthTimeout returns how long a counted boot may take to become healthy. chalkd's unit passes
// the seconds in CHALKD_HEALTH_TIMEOUT, the same time the boot's health check waits. It is zero
// when the variable is not set.
func healthTimeout(getenv func(string) string) (time.Duration, error) {
	v := getenv("CHALKD_HEALTH_TIMEOUT")
	if v == "" {
		return 0, nil
	}
	seconds, err := strconv.Atoi(v)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("CHALKD_HEALTH_TIMEOUT takes a number of seconds, not %q", v)
	}
	return time.Duration(seconds) * time.Second, nil
}

func (d daemon) serve() error {
	paths := chalkd.DefaultPaths()
	creds, err := loadCredentials(paths.StateDir, "/etc/chalkos/bootstrap-ca.pem", paths.RunDir, time.Now())
	if err != nil {
		return err
	}
	fingerprint, err := creds.fingerprint()
	if err != nil {
		return err
	}
	inPlace := install.ForNode(paths.StateDir, paths.RunDir)
	srv := &chalkd.Server{
		Mode:         creds.mode,
		Installer:    os.Getenv("CHALKD_INSTALLER") == "1",
		Container:    platform.Container(),
		AnyClient:    creds.clientCAs == nil,
		ClientCAs:    creds.clientCAs,
		BootstrapCAs: creds.bootstrapCAs,
		Fingerprint:  fingerprint,
		Certificate:  creds.node,
		Paths:        paths,
		Run:          tool.ExecRunner{},
		Host:         storage.DefaultHost(),
		Loader:       nodeconfig.Default(),
		InPlace:      inPlace.InPlace,
		RemoveState:  inPlace.RemoveState,
		FromParts:    install.ForInstaller(paths.RunDir).FromParts,
	}
	// systemctl returns a function that runs a verb that ends the boot, for use after a response
	// was sent.
	systemctl := func(verb string) func() error {
		return func() error {
			_, err := tool.Run(context.Background(), srv.Run, "systemctl", verb)
			return err
		}
	}
	srv.RebootNode = systemctl("reboot")
	srv.PowerOffNode = systemctl("poweroff")

	// The running image's contract does not change while it runs.
	if srv.Loader.Contract, err = contract.Load(contract.DefaultDir, contract.RenderRoot(srv.Loader.Render.Root)); err != nil {
		return err
	}
	// The image's build already checked its hooks and descriptor. If they do not parse, chalkd or
	// the image is broken, and chalkd does not start. Maintenance mode runs no hooks.
	var bundle *orchestration.Bundle
	if creds.mode == nodev1.Mode_MODE_NORMAL {
		if bundle, err = loadBundle(contract.DefaultDir); err != nil {
			return err
		}
		srv.HookTable = hookTable(bundle)
	}
	srv.RenewOnApplyConfig = renewOnApplyConfig(os.Getenv)
	// The image's chalkos.console options control whether chalkd serves the console on its socket,
	// and whether the console may take actions.
	serveConsole := os.Getenv("CHALKD_CONSOLE") == "1"
	srv.ConsoleActions = os.Getenv("CHALKD_CONSOLE_ACTIONS") == "1"
	if srv.Flavor, err = imageFlavor(); err != nil {
		return err
	}

	log.Print(modeLine(creds, srv.Fingerprint))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// These loops resume a trial and prune hook results until chalkd stops. On every way out,
	// whether a signal or a failed server, ctx ends and chalkd waits for them.
	var loops sync.WaitGroup
	defer func() {
		stop()
		loops.Wait()
	}()
	ln, err := net.Listen("tcp", ":50000")
	if err != nil {
		return err
	}
	if creds.mode == nodev1.Mode_MODE_NORMAL {
		// A trial is confirmed only if the node passes the boot's health check. The units to ignore
		// are in CHALKD_HEALTH_IGNORE_UNITS, separated by spaces.
		h := chalkd.DefaultHealth()
		h.IgnoreUnits = strings.Fields(os.Getenv("CHALKD_HEALTH_IGNORE_UNITS"))
		h.RequireUnits = strings.Fields(os.Getenv("CHALKD_HEALTH_REQUIRE_UNITS"))
		// If the node health hooks cannot be set up, chalkd still serves. The health checks try
		// again and report the error.
		if err := h.UseNodeHooks(srv, bundle, srv.NodeName()); err != nil {
			log.Printf("set up the node health hooks: %v", err)
			h.NodeHooksAtCheck(srv, func() (*orchestration.Bundle, error) { return bundle, nil })
		}
		srv.Healthy, srv.StatusHealthy = h.CheckIgnoring, h.CheckRecent
		// The flavor's services read the node's trust and certificate from /run/chalkos/node. If
		// writing them fails, chalkd still serves, and the next change writes them again.
		if err := srv.PublishNode(); err != nil {
			log.Printf("publish the node's trust: %v", err)
		}
		if srv.HealthTimeout, err = healthTimeout(os.Getenv); err != nil {
			return err
		}
		// A node renews its certificate from its own node issuer, or through the node its image
		// names. With an image that does neither, the renewal only logs once the certificate is
		// due, and Status shows the command chalkctl node renew.
		renews, err := srv.Renews()
		if err != nil {
			return fmt.Errorf("the image's declarations of materials: %w", err)
		}
		var issue func(context.Context, []byte) (string, error)
		if renews {
			issue = srv.IssueOwn
		}
		srv.Renewal = chalkd.NewNodeRenewal(creds.node, issue)
		go srv.Renewal.Run(ctx)
		// A trial from before this start needs srv.Renewal and the image's flavor, so it resumes
		// only now. chalkd is already listening, so the node stays reachable meanwhile. The loop
		// ends with ctx, and chalkd waits for it.
		loops.Go(func() { srv.ResumeTrial(ctx) })
		loops.Go(func() { srv.PruneHookResults(ctx) })
	}
	go announceAddresses(ctx, srv.CurrentFingerprint)
	// Logs streams can be cut when chalkd stops, because they have no work to finish.
	srv.Stopping = ctx
	api := apiServer(srv, chalkd.TLSConfig(creds.getCertificate(), creds.clientCAs))
	servers := []*http.Server{api}
	served := make(chan error, 1)
	go func() { served <- api.ServeTLS(ln, "", "") }()
	// The console is optional. If it fails, chalkd still serves the network.
	if serveConsole {
		if cln, err := chalkd.ListenConsole(paths.RunDir); err != nil {
			log.Printf("listen for the console: %v", err)
		} else {
			console := httpServer(srv.ConsoleHandler(), nil)
			servers = append(servers, console)
			go func() {
				if err := console.Serve(cln); !errors.Is(err, http.ErrServerClosed) {
					log.Printf("serve the console: %v", err)
				}
			}()
		}
	}
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	stopServing(srv, servers)
	return nil
}

// drainTimeout limits how long a stopping chalkd waits for running calls and changes of the node.
// It must stay below the TimeoutStopSec of chalkd.service, 90 seconds, after which systemd kills
// chalkd.
const drainTimeout = 60 * time.Second

// stopServing lets the servers' calls end. It then waits for changes that run outside a call, such
// as the rollback at a trial's deadline. Both must finish within drainTimeout, and a call still
// running then is cut off.
func stopServing(srv *chalkd.Server, servers []*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, hs := range servers {
		wg.Go(func() {
			if err := hs.Shutdown(ctx); err != nil {
				log.Printf("stop: calls still run after %v; cutting them off", drainTimeout)
				hs.Close()
			}
		})
	}
	wg.Wait()
	if err := srv.Drain(ctx); err != nil {
		log.Printf("stop: %v after %v; stopping anyway", err, drainTimeout)
	}
}

// httpServer returns a server that limits what a client can hold without sending requests: the time
// to send headers, their size, and idle connections. It has no read or write timeout, because that
// would cut off Install while it streams an image and Logs while it follows the journal.
func httpServer(h http.Handler, cfg *tls.Config) *http.Server {
	return &http.Server{
		Handler:           h,
		TLSConfig:         cfg,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// apiServer serves srv's API on the network. It tracks the connections, so that a new trust can
// close those of a peer it refuses.
func apiServer(srv *chalkd.Server, cfg *tls.Config) *http.Server {
	open := &conns{}
	srv.CloseRefused = open.closeRefused
	hs := httpServer(srv.Handler(), cfg)
	hs.ConnState = open.state
	return hs
}

// announceAddresses prints the node's addresses and the fingerprint whenever either changes. An
// operator at the console needs them to reach and verify the node. It checks every 5 seconds until
// ctx ends.
func announceAddresses(ctx context.Context, fingerprint func() string) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var last string
	for {
		if line := "addresses " + addresses() + "; certificate fingerprint " + fingerprint(); line != last {
			last = line
			log.Print(line)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func addresses() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "unknown"
	}
	var ips []string
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			ips = append(ips, n.IP.String())
		}
	}
	slices.Sort(ips)
	if len(ips) == 0 {
		return "none yet"
	}
	return strings.Join(ips, " ")
}

// loadBundle reads the image's hook table and orchestration descriptor from dir. It returns nil for
// an image with neither.
func loadBundle(dir string) (*orchestration.Bundle, error) {
	var files [2][]byte
	for i, name := range []string{orchestration.File, hook.TableFile} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		files[i] = data
	}
	b, err := orchestration.Load(files[0], files[1])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return b, nil
}

// hookTable returns the hook table of the image's bundle b, or nil without a bundle.
func hookTable(b *orchestration.Bundle) *hook.Table {
	if b == nil {
		return nil
	}
	return b.Hooks
}
