// Package chalkd is the node agent's API server. In maintenance mode, before the node is installed,
// it serves a self-signed certificate and installs the node. In normal mode it serves the node
// certificate, requires client certificates from the cluster CA, and applies identities.
package chalkd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/chalkos-dev/chalkos/pkg/api/hook/v1/hookv1connect"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/renewal"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/diagnostics"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	imageflavor "github.com/chalkos-dev/chalkos/pkg/flavor"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/hook/runner"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/install"
	"github.com/chalkos-dev/chalkos/pkg/modulepolicy"
	"github.com/chalkos-dev/chalkos/pkg/nodeconfig"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/storage/node"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

const (
	maintenance = nodev1.Mode_MODE_MAINTENANCE
	normal      = nodev1.Mode_MODE_NORMAL
)

const (
	// maxMessageBytes limits each request message, both as received and after decompression. The
	// largest messages are those of an install. A header has the identity or config, certificates,
	// repart definitions and, from the installer, the target image's schemas, which together stay
	// under 1 MiB. An image chunk from chalkctl is 1 MiB.
	maxMessageBytes = 4 << 20
	// maxLogStreams limits concurrent Logs calls from the network. Each keeps a journalctl process
	// running until the client disconnects. See logLimits for the other limits.
	maxLogStreams = 8
	// maxDiagnosticRuns limits concurrent RunDiagnostic calls from the network. Each keeps a
	// transient unit until its command ends. See diagnosticLimits for the other limits.
	maxDiagnosticRuns = 4
)

// Paths are the files chalkd reads and writes. Tests use PathsUnder with a temporary directory.
type Paths struct {
	// StateDir is where STATE is mounted.
	StateDir string
	// BootDisk and BootPartitions are udev's links to the boot disk and its partitions.
	BootDisk       string
	BootPartitions string
	OSRelease      string
	EFIVars        string
	// TPM is the directory that lists the node's TPMs. EventLog is the log of what the firmware
	// measured into the TPM.
	TPM           string
	EventLog      string
	StorageStatus string
	MountInfo     string
	// SecurityFS is where securityfs is mounted. ModulePolicy is the initrd's record of loading the
	// module policy.
	SecurityFS   string
	ModulePolicy string
	// ESP is where the ESP is mounted. Cmdline is the kernel's command line, and BootID the
	// kernel's ID of this boot.
	ESP     string
	Cmdline string
	BootID  string
	// FailedBoot is the file on VAR with what chalkd and the health check logged during the last
	// boot that was not found healthy.
	FailedBoot string
	// RunDir is chalkd's directory on /run, where it mounts what it checks and installs.
	RunDir string
	// EffectsBaseline is a file in RunDir with the config, facts and outputs from before the first
	// delivery that failed part way. Later effects compare with it until a delivery is applied
	// completely.
	EffectsBaseline string
}

// DefaultPaths returns the paths on a node, or in a container on the container platform.
func DefaultPaths() Paths {
	if platform.Container() {
		return containerPathsUnder("/")
	}
	return PathsUnder("/")
}

// PathsUnder returns the paths of a node whose file system is below root. BootDisk and
// BootPartitions are the same under any root, because storage.Host resolves device names below its
// own roots.
func PathsUnder(root string) Paths {
	at := func(path string) string { return filepath.Join(root, path) }
	runDir := at("/run/chalkd")
	return Paths{
		StateDir:        at(storage.StateDir),
		BootDisk:        node.DefaultBootDisk,
		BootPartitions:  node.DefaultBootPartitions,
		OSRelease:       at("/etc/os-release"),
		EFIVars:         at("/sys/firmware/efi/efivars"),
		TPM:             at("/sys/class/tpm"),
		EventLog:        at(secureboot.EventLog),
		StorageStatus:   at("/run/chalkos/storage-status.json"),
		MountInfo:       at("/proc/self/mountinfo"),
		SecurityFS:      at("/sys/kernel/security"),
		ModulePolicy:    at(filepath.Join("/run", modulepolicy.RecordFile)),
		ESP:             at("/efi"),
		Cmdline:         at("/proc/cmdline"),
		BootID:          at("/proc/sys/kernel/random/boot_id"),
		FailedBoot:      at("/var/lib/chalkd/failed-boot"),
		RunDir:          runDir,
		EffectsBaseline: filepath.Join(runDir, "effects-baseline.json"),
	}
}

// Server implements the node API.
type Server struct {
	Mode nodev1.Mode
	// Installer is set on the installer image, which installs nodes to other disks.
	Installer bool
	// Container is set on the container platform. A container runs on its host's kernel and has no
	// disk, firmware or boot loader of its own.
	Container bool
	// BootstrapCAs are the image's Bootstrap CAs, which Info reports. If there are any, maintenance
	// mode accepts only their clients. The list is empty in normal mode.
	BootstrapCAs []*x509.Certificate
	// AnyClient accepts clients without certificates, as admins. It is set only in maintenance mode
	// on an image without a bootstrap CA.
	AnyClient bool
	// Fingerprint is the SHA-256 of the certificate chalkd served when it started, in either mode.
	// Use CurrentFingerprint after renewals of the node certificate.
	Fingerprint string
	// ClientCAs returns the CAs that every call is verified against, the same as for TLSConfig.
	// These are the cluster CAs in normal mode and the image's bootstrap CAs in maintenance mode.
	// If it is nil, those of Certificate are used.
	ClientCAs func() *x509.CertPool
	// Certificate is the node certificate chalkd serves in normal mode.
	Certificate *NodeCertificate
	Paths       Paths
	Run         tool.Runner
	Host        storage.Host
	// Loader applies the node's stored config, as chalkos-config.service does at boot.
	Loader nodeconfig.Loader
	// InPlace and FromParts install the node. Tests replace them.
	InPlace   func(ctx context.Context, req install.Request, rootHash []byte) error
	FromParts func(context.Context, install.PartsRequest) error
	// RemoveState deletes the STATE on a node's own disk when the node is in maintenance mode. The
	// next boot creates it again. Tests replace it.
	RemoveState func(ctx context.Context) error
	// WriteEFIVariable writes an EFI variable's attributes and payload to path, its file in
	// efivarfs. If it is nil, the variable is written through efivarfs. Tests replace it.
	WriteEFIVariable func(path string, attrs uint32, payload []byte) error
	// CheckImage runs the checker of an image that is not running. If it is nil, the checker runs
	// in imagecheck's sandbox. Tests run it in their own process.
	CheckImage imagecheck.Runner
	// Healthy makes the same checks as the health check at boot, including the image's flavor.
	// ConfirmConfig waits for it before it ends a trial. ignore lists units to ignore for the
	// trial, in addition to those the image ignores. If it is nil, the node counts as healthy.
	// Tests replace it.
	Healthy func(ctx context.Context, ignore []string) error
	// StatusHealthy is the same check for Status. It may reuse an answer of the node health hooks
	// that is a few seconds old. If it is nil, the node counts as healthy. Tests replace it.
	StatusHealthy func(ctx context.Context) error
	// HealthTimeout is how long a counted boot of the image may take to become healthy. Status
	// reports a boot as settled when this time has passed after systemd finished starting it.
	HealthTimeout time.Duration
	// Monotonic reads CLOCK_MONOTONIC, the clock of systemd's boot timestamps. If it is nil, the
	// kernel's clock is read. Tests replace it.
	Monotonic func() (time.Duration, error)
	// Statfs returns the size and used bytes of the file system mounted at path. If it is nil, the
	// kernel is asked. Tests replace it.
	Statfs func(path string) (size, used uint64, err error)
	// Journal streams this boot's journal for a Logs request, of one unit or one hook call. If
	// lines is not zero, it starts at that many last entries. If it is nil, journalctl runs. Tests
	// replace it.
	Journal func(ctx context.Context, req *nodev1.LogsRequest) (io.ReadCloser, error)
	// RebootNode starts the node's reboot. It is called after the response was sent.
	RebootNode func() error
	// PowerOffNode starts the node's power-off. It is called after the response was sent.
	PowerOffNode func() error
	// AfterResponse runs f when the response has had time to reach the client, as before a reboot.
	// If it is nil, f runs after a second. Tests replace it to choose the time.
	AfterResponse func(f func())
	// Facts runs the commands of facts. If it is nil, they run with systemd-run. Tests replace it.
	Facts facts.Runner
	// Diagnose runs the diagnostics' commands. If it is nil, they run as transient systemd units.
	// Tests replace it.
	Diagnose diagnostics.Runner
	// HookTable is the image's hook table from /etc/chalkos/hooks.json. It is nil on an image
	// without hooks, where HookService.Run refuses every call.
	HookTable *hook.Table
	// HookRunner runs hook programs. If it is nil, they run as transient systemd units. Tests
	// replace it.
	HookRunner runner.Runner
	// HookJournal writes a hook's log lines. If it is nil, they go to the journal. Tests replace
	// it.
	HookJournal func(fields map[string]string) func(runner.Line)
	// Flavor is the flavor from the image's flavor file, or imageflavor.None for an image without a
	// flavor.
	Flavor string
	// Renewal renews the node certificate in normal mode, using the image's issuer if there is one.
	// It is nil in maintenance mode.
	Renewal *renewal.Renewal
	// RenewOnApplyConfig renews the node certificate and the flavor's certificates after each
	// ApplyConfig with config, even if they are not due. Only test images set it, so that a test
	// sees a renewal.
	RenewOnApplyConfig bool
	// ConsoleActions lets the console reboot and shut down the node, roll back its image and
	// config, clear its fence, and run the diagnostics of operators. It is set by the image's
	// option chalkos.console.actions.enable.
	ConsoleActions bool
	// Stopping ends when chalkd stops, which also ends the Logs streams. If it is nil, they are not
	// ended.
	Stopping context.Context
	// CloseRefused closes the open connections whose presented certificates check refuses. The
	// peer's own certificate is the first, its intermediates follow. It returns the peers with their number of closed connections, such as "cp2 (2 connections)". This is needed
	// when a new trust refuses a peer, because the check of each request does not cover idle
	// connections and streams that were already admitted. If it is nil, no connection is closed.
	CloseRefused func(check func(presented []*x509.Certificate) error) []string

	// clock returns the time that client certificates are verified at. If it is nil, the system
	// clock is used.
	clock func() time.Time
	// slots are the image slots that upgrades, activations and image rollbacks change. If nil, the
	// boot disk's are used. Tests set their own.
	slots imageSlots

	// mu serialises calls that change the node.
	mu        sync.Mutex
	installed bool
	// fenceMu serialises access to the fence file and guards fence.
	fenceMu sync.Mutex
	// fence is the fence file's token at the last admission, or nil if there was none.
	// rpc.FenceStill checks admitted calls against it.
	fence *fencefile.Record
	// activating is the live delivery. Status reads its stored record without mu.
	activating liveActivation
	// upgrading is held during an upgrade. An upgrade changes only the inactive slot and the ESP.
	upgrading sync.Mutex
	// upgradingBy and muBy record which changes hold s.upgrading and s.mu.
	upgradingBy, muBy changeHolder
	// goingDown is set when a reboot or shutdown has started. It holds s.upgrading and s.mu until
	// the node is down.
	goingDown atomic.Bool
	// trial rolls back the config on trial at its deadline. s.mu guards it.
	trial trialDeadline
	// logStreams counts the running Logs calls.
	logStreams quota
	// diagnosticRuns counts the running RunDiagnostic calls.
	diagnosticRuns quota
	// hookSchemas has the compiled JSON Schemas of HookTable's hooks, by compiledKey.
	hookSchemas sync.Map
	// hookSteps reserves a write hook's run and step for one call at a time.
	hookSteps stepReservations
	// hookGrants serialises granting hook materials, because concurrent calls may do it.
	hookGrants sync.Mutex
	// hookResultsMu is locked for reading while a write hook's result is written, and for writing
	// while pruning removes a run's directory.
	hookResultsMu sync.RWMutex
	// streamIdle limits how long the client of an install or an upgrade may send nothing. Zero
	// means idleStream. Tests use a shorter time.
	streamIdle time.Duration
}

// Offline returns a Server for commands that do not serve the API, such as check, health and the
// flavors' own. Their plugins are bound to it. It runs commands on the node and reads the files at
// paths.
func Offline(paths Paths) *Server {
	return &Server{Paths: paths, Run: tool.ExecRunner{}}
}

// permissions has the modes, least role, console access and fencing of each procedure of the node
// API. The authorizer refuses a procedure without an entry.
var permissions = map[string]rpc.Permission{
	nodev1connect.NodeServiceInfoProcedure:              {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	nodev1connect.NodeServiceDisksProcedure:             {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	nodev1connect.NodeServiceContractProcedure:          {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	nodev1connect.NodeServiceInstallProcedure:           {Modes: rpc.MaintenanceOnly, Role: pki.RoleAdmin},
	nodev1connect.NodeServiceEnrollSecureBootProcedure:  {Modes: rpc.MaintenanceOnly, Role: pki.RoleAdmin},
	nodev1connect.NodeServiceSecureBootDriversProcedure: {Modes: rpc.MaintenanceOnly, Role: pki.RoleReader},
	nodev1connect.NodeServiceApplyConfigProcedure:       {Modes: rpc.NormalOnly, Role: pki.RoleAdmin, Fenced: true, Unfenced: dryRunRequest},
	nodev1connect.NodeServiceGetConfigProcedure:         {Modes: rpc.NormalOnly, Role: pki.RoleAdmin},
	nodev1connect.NodeServiceResetVolumeProcedure:       {Modes: rpc.NormalOnly, Role: pki.RoleAdmin, Fenced: true},
	nodev1connect.NodeServiceRollbackConfigProcedure:    {Modes: rpc.NormalOnly, Role: pki.RoleAdmin, Console: rpc.ConsoleAction, Fenced: true},
	nodev1connect.NodeServiceConfirmConfigProcedure:     {Modes: rpc.NormalOnly, Role: pki.RoleAdmin, Fenced: true},
	nodev1connect.NodeServiceStatusProcedure:            {Modes: rpc.NormalOnly, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	nodev1connect.NodeServiceLogsProcedure:              {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	nodev1connect.NodeServiceRebootProcedure:            {Modes: rpc.AnyMode, Role: pki.RoleOperator, Console: rpc.ConsoleAction, Fenced: true},
	nodev1connect.NodeServiceShutdownProcedure:          {Modes: rpc.AnyMode, Role: pki.RoleOperator, Console: rpc.ConsoleAction, Fenced: true},
	nodev1connect.NodeServiceDiagnosticsProcedure:       {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	// RunDiagnostic also needs the diagnostic's own role. The handler checks that, because this
	// table does not depend on the request.
	nodev1connect.NodeServiceRunDiagnosticProcedure: {Modes: rpc.AnyMode, Role: pki.RoleReader, Console: rpc.ConsoleAllowed},
	// Upgrade needs the admin role if its header has config or a fallback secret, like ApplyConfig.
	// The handler checks that, because this table does not depend on the header.
	nodev1connect.NodeServiceUpgradeProcedure:         {Modes: rpc.NormalOnly, Role: pki.RoleOperator, Fenced: true},
	nodev1connect.NodeServiceActivateImageProcedure:   {Modes: rpc.NormalOnly, Role: pki.RoleOperator, Fenced: true},
	nodev1connect.NodeServiceDeactivateImageProcedure: {Modes: rpc.NormalOnly, Role: pki.RoleOperator, Fenced: true},
	nodev1connect.NodeServiceRollbackImageProcedure:   {Modes: rpc.NormalOnly, Role: pki.RoleOperator, Console: rpc.ConsoleAction, Fenced: true},
	// Fence raises the node's fence. The authorizer stores the token before the handler runs. The
	// console, and only the console, can also clear the fence with it.
	nodev1connect.NodeServiceFenceProcedure:       {Modes: rpc.NormalOnly, Role: pki.RoleOperator, Console: rpc.ConsoleAction, Fenced: true},
	nodev1connect.NodeServiceUpdateTrustProcedure: {Modes: rpc.NormalOnly, Role: pki.RoleAdmin, Fenced: true, Console: rpc.ConsoleDenied},
	// IssueNodeCertificate changes nothing on the issuing node, so it is not fenced.
	nodev1connect.NodeServiceIssueNodeCertificateProcedure: {Modes: rpc.NormalOnly, Role: pki.RoleNode, Console: rpc.ConsoleDenied},
}

// dryRunRequest reports whether req is an ApplyConfig dry run, which changes nothing.
func dryRunRequest(req any) bool {
	r, ok := req.(*nodev1.ApplyConfigRequest)
	return ok && r.DryRun
}

// Permissions returns the permissions of the node API's procedures, for the tests of its clients.
func Permissions() map[string]rpc.Permission { return maps.Clone(permissions) }

// gate says where a procedure may be called. It has the procedure's permission and its flavor,
// which is imageflavor.None for the node API.
type gate struct {
	rpc.Permission
	flavor string
	// authorize is for procedures with Permission.Unfenced. It refuses a request that the caller
	// may not make before the request's token is admitted. Such a caller can then not raise the
	// fence.
	authorize func(ctx context.Context, req any) error
	// nodePeers also admits node peers, whatever Permission.Role says. The handler checks what a
	// node peer may call. HookService.Run, for example, lets it call only hooks of the node role.
	nodePeers bool
}

// gates returns the permissions of the node API and of every plugin's API. If the image does not
// have a procedure's flavor, the authorizer refuses the procedure as unimplemented. A flavor's
// handlers therefore run only on images with that flavor.
func (s *Server) gates() map[string]gate {
	g := map[string]gate{}
	for procedure, p := range permissions {
		g[procedure] = gate{Permission: p, flavor: imageflavor.None}
	}
	g[hookv1connect.HookServiceRunProcedure] = gate{rpc.Permission{
		Modes: rpc.NormalOnly, Role: pki.RoleReader, Console: rpc.ConsoleAllowed,
		// The request decides whether the hook reads or writes. A read hook is not fenced. A write
		// hook is admitted by its token after its caller's role was checked. Run checks each hook's
		// role again.
		Fenced: true, Unfenced: s.readHook,
	}, imageflavor.None, s.hookFenceRole, true}
	return g
}

type roleKey struct{}

// consoleKey marks a call on the console's socket. Such a call has no role, so Permission.Console
// decides.
type consoleKey struct{}

// onConsole reports whether the call came through the console's socket.
func onConsole(ctx context.Context) bool {
	console, _ := ctx.Value(consoleKey{}).(bool)
	return console
}

// unverifiedKey is the context key for why a client certificate no longer verifies.
type unverifiedKey struct{}

// refusedPeerKey is the context key for why a verified peer is refused. The peer is a node of
// another cluster, or the node's lists refuse it.
type refusedPeerKey struct{}

// Handler serves the node API and every plugin's API. The role comes from the chains of the client
// certificate, see pki.ClientRole.
//
// The chains are verified again for every request, against the cluster CAs the node trusts at that
// time. With only the chains from the TLS handshake, a client could keep its access as long as its
// connection stays open, even after its certificate expired or the node stopped trusting its root.
func (s *Server) Handler() http.Handler {
	mux := s.mux()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var role pki.Role
		ctx := r.Context()
		switch {
		case r.TLS != nil && len(r.TLS.PeerCertificates) > 0:
			chains, err := s.verifyClient(r.TLS.PeerCertificates)
			if err != nil {
				// The certificate will not verify again on this connection. Make the client open a
				// new one, whose handshake uses the current cluster CAs.
				w.Header().Set("Connection", "close")
				ctx = context.WithValue(ctx, unverifiedKey{}, err)
				break
			}
			role, _ = pki.ClientRole(chains)
			if err := s.checkPeer(role, chains[0]); err != nil {
				issuer := ""
				if len(chains[0]) > 1 {
					issuer = chains[0][1].Subject.CommonName
				}
				log.Printf("rejected peer %s (issuer %s): %v", chains[0][0].Subject.CommonName, issuer, err)
				w.Header().Set("Connection", "close")
				ctx = context.WithValue(ctx, refusedPeerKey{}, err)
				role = ""
				break
			}
			ctx = rpc.WithPeer(ctx, chains[0][0])
		case s.AnyClient:
			role = pki.RoleAdmin
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(ctx, roleKey{}, role)))
	})
}

// checkPeer makes further checks on a verified client. It refuses a node peer whose certificate is
// not from a node issuer of the node's cluster. It also refuses any peer that is in the revocation
// list or the retired names. In maintenance mode the server has no node certificate and checks
// neither.
func (s *Server) checkPeer(role pki.Role, chain []*x509.Certificate) error {
	if s.Certificate == nil {
		return nil
	}
	if role == pki.RoleNode {
		if err := s.Certificate.CheckNodePeer(chain); err != nil {
			return err
		}
	}
	return s.Certificate.CheckRevoked(chain[0])
}

// ConsoleHandler serves the node API and every plugin's API to the console on chalkd's local
// socket. Its calls have no role. Each procedure's Permission.Console decides whether they are
// allowed.
func (s *Server) ConsoleHandler() http.Handler {
	mux := s.mux()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), consoleKey{}, true)))
	})
}

// responseKey is the context key of a call's http.ResponseController. A handler uses it to limit
// its reads.
type responseKey struct{}

// mux serves the node API and every plugin's API behind the authorizer.
func (s *Server) mux() http.Handler {
	server := connect.NewServer(authorizer{s: s, gates: s.gates()}.intercept, errorCodes)
	nodev1connect.RegisterNodeServiceHandler(server, s)
	hookv1connect.RegisterHookServiceHandler(server, hookService{s})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server,
		connecthttp.WithReadMaxBytes(maxMessageBytes),
		// chalkd's clients do not compress requests. Refusing compression saves chalkd the cost of
		// decompressing up to the limit.
		connecthttp.WithCompressors(),
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), responseKey{}, http.NewResponseController(w))))
	})
}

// verifyClient verifies a client's certificate with pki.VerifyClient, against the cluster CAs the
// node trusts now.
func (s *Server) verifyClient(presented []*x509.Certificate) ([][]*x509.Certificate, error) {
	var roots *x509.CertPool
	switch {
	case s.ClientCAs != nil:
		roots = s.ClientCAs()
	case s.Certificate != nil:
		roots = s.Certificate.ClientCAs()
	}
	if roots == nil {
		return nil, errors.New("the node trusts no cluster CA")
	}
	now := time.Now()
	if s.clock != nil {
		now = s.clock()
	}
	return pki.VerifyClient(presented, roots, now)
}

// authorizer decides whether a call may run. It refuses, in this order:
//   - a procedure of a flavor the image does not have
//   - a client whose certificate does not verify, or whose node is refused
//   - what the node's platform cannot do, see refuseOnContainer
//   - a call in the wrong mode
//   - a call without the needed role or, on the console's socket, one the console may not make
//
// It then admits a fenced call by its token.
type authorizer struct {
	s     *Server
	gates map[string]gate
}

func (a authorizer) check(ctx context.Context, procedure string) error {
	r, ok := a.gates[procedure]
	if !ok {
		return connect.Errorf(connect.CodeUnimplemented, "%s is not served", procedure)
	}
	if err, ok := ctx.Value(unverifiedKey{}).(error); ok {
		return connect.Errorf(connect.CodeUnauthenticated, "the client certificate does not verify against the cluster CAs the node trusts: %v", err).WithCause(err)
	}
	if err, ok := ctx.Value(refusedPeerKey{}).(error); ok {
		return connect.Errorf(connect.CodeUnauthenticated, "%v", err).WithCause(err)
	}
	// What a container cannot do is refused first, whatever the mode and role. Callers of
	// maintenance mode's procedures then also learn the reason.
	if err := a.s.refuseOnContainer(procedure); err != nil {
		return domainCodes.Error(err)
	}
	if !slices.Contains(r.Modes, a.s.Mode) {
		if a.s.Mode == maintenance {
			return connect.NewError(connect.CodeFailedPrecondition, "the node is in maintenance mode; install it first")
		}
		return connect.NewError(connect.CodeFailedPrecondition, "the node is installed")
	}
	if onConsole(ctx) {
		return a.checkConsole(procedure, r.Console)
	}
	role, _ := ctx.Value(roleKey{}).(pki.Role)
	if !role.Allows(r.Role) && (!r.nodePeers || role != pki.RoleNode) {
		return connect.Errorf(connect.CodePermissionDenied, "%s needs the %s role", procedure, r.Role)
	}
	return nil
}

// checkConsole refuses a procedure that the console may not call. It refuses the console's actions
// if the image turns them off.
func (a authorizer) checkConsole(procedure string, c rpc.Console) error {
	switch {
	case c == rpc.ConsoleAllowed, c == rpc.ConsoleAction && a.s.ConsoleActions:
		return nil
	case c == rpc.ConsoleAction:
		return connect.NewError(connect.CodePermissionDenied, "the image turns the console's actions off")
	}
	return connect.Errorf(connect.CodePermissionDenied, "the console may not call %s", procedure)
}

// intercept checks a call before its request is read. It first checks the gate, where the refusals
// for containers come before the mode and role checks. For a procedure that changes the node, it
// then checks the fence.
func (a authorizer) intercept(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		if err := a.check(ctx, spec.Procedure); err != nil {
			return err
		}
		// Maintenance mode has no STATE to store a fence on. The console's calls are for
		// emergencies. Neither is fenced.
		g := a.gates[spec.Procedure]
		if !g.Fenced || a.s.Mode != normal || onConsole(ctx) {
			return next(ctx, spec, stream)
		}
		if g.Unfenced != nil {
			// Only the request says whether the call changes anything, so it is admitted after the
			// request was read.
			r := &admitOnReceive{ServerStream: stream, a: a, ctx: ctx, unfenced: g.Unfenced, authorize: g.authorize}
			return next(rpc.WithFenceCheck(ctx, r.still), spec, r)
		}
		still, err := a.fence(ctx)
		if err != nil {
			return domainCodes.Error(err)
		}
		return next(rpc.WithFenceCheck(ctx, still), spec, stream)
	}
}

// fence admits a call of a fenced procedure by its token. It returns the check that rpc.FenceStill
// makes for the call.
func (a authorizer) fence(ctx context.Context) (still func() error, err error) {
	admitted, err := a.s.admitFence(callFence(ctx))
	if err != nil {
		return nil, err
	}
	return func() error { return a.s.fenceStill(admitted) }, nil
}

// admitOnReceive is the stream of a procedure with Permission.Unfenced. It admits the call by its
// token when the first request was read. A request that changes nothing passes unfenced.
type admitOnReceive struct {
	connect.ServerStream
	a        authorizer
	ctx      context.Context
	unfenced func(req any) bool
	// authorize, if set, can refuse a request before its token is admitted.
	authorize func(ctx context.Context, req any) error
	received  bool
	// check is the fence check of the admitted call. It is nil for a call that passed unfenced.
	check func() error
}

func (r *admitOnReceive) Receive(msg any) error {
	if err := r.ServerStream.Receive(msg); err != nil || r.received {
		return err
	}
	r.received = true
	if r.unfenced(msg) {
		return nil
	}
	if r.authorize != nil {
		if err := r.authorize(r.ctx, msg); err != nil {
			return domainCodes.Error(err)
		}
	}
	check, err := r.a.fence(r.ctx)
	if err != nil {
		return domainCodes.Error(err)
	}
	r.check = check
	return nil
}

// still implements rpc.FenceStill for the call. It uses the call's check once the call was admitted
// by its token.
func (r *admitOnReceive) still() error {
	if r.check == nil {
		return nil
	}
	return r.check()
}

// domainCodes maps the domain errors that chalkd's handlers return without a code. A refused image
// or activation is a failed precondition. For config refused by an image's check, see refusalCode.
// Cluster CAs that the node refuses to trust are the client's error.
var domainCodes = rpc.Codes{
	rpc.CodeFor[*upgrade.RefusalError](connect.CodeFailedPrecondition),
	rpc.CodeFor[*upgrade.CheckError](connect.CodeFailedPrecondition),
	rpc.CodeFor[*upgrade.StagedRetiredError](connect.CodeFailedPrecondition),
	rpc.CodeFor[refusedTrust](connect.CodeInvalidArgument),
	refusalCode,
}

// errorCodes turns the error of a handler, chalkd's or a plugin's, into the *connect.Error for the
// response. It has the whole text. The code is the error's own, that of a domain error it wraps, or
// else CodeInternal. Handlers set a code with rpc.Errorf and wrap everything else with fmt.Errorf,
// which keeps the error chain.
func errorCodes(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		if err := next(ctx, spec, stream); err != nil {
			return domainCodes.Error(err)
		}
		return nil
	}
}

// TLSConfig calls getCertificate for the certificate of each connection. If clientCAs is set, it
// requires client certificates that verify against the pool clientCAs returns for each connection.
// The cluster CAs a node trusts can therefore change without a restart.
func TLSConfig(getCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error), clientCAs func() *x509.CertPool) *tls.Config {
	cfg := &tls.Config{GetCertificate: getCertificate, MinVersion: tls.VersionTLS13}
	if clientCAs != nil {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			c := cfg.Clone()
			c.GetConfigForClient = nil
			c.ClientCAs = clientCAs()
			return c, nil
		}
	}
	return cfg
}

// StaticCAs returns a function that always returns pool, for maintenance mode.
func StaticCAs(pool *x509.CertPool) func() *x509.CertPool {
	if pool == nil {
		return nil
	}
	return func() *x509.CertPool { return pool }
}

// hostOps returns the tools that mount and open volumes on the booted system. They run commands
// with s.Run and use chalkd's mount table and the host's /dev.
func (s *Server) hostOps() hostops.Tools {
	return hostops.Tools{Run: s.Run, MountInfo: s.Paths.MountInfo, DevRoot: s.Host.DevRoot}
}

// storage returns the node's storage setup as the booted system sees it.
func (s *Server) storage() *node.Storage {
	return &node.Storage{
		Run:            s.Run,
		Host:           s.Host,
		Ops:            s.hostOps(),
		StateDir:       s.Paths.StateDir,
		BootDisk:       s.Paths.BootDisk,
		BootPartitions: s.Paths.BootPartitions,
		StatusFile:     s.Paths.StorageStatus,
	}
}

// recorded reads the storage section and pins from STATE.
func (s *Server) recorded() (storage.Section, storage.Pins, error) {
	st := s.storage()
	section, err := storage.ReadSection(st.SectionFile())
	if err != nil {
		return storage.Section{}, storage.Pins{}, fmt.Errorf("read the recorded storage section: %w", err)
	}
	pins, err := storage.ReadPins(st.PinsFile())
	if err != nil {
		return storage.Section{}, storage.Pins{}, err
	}
	return section, pins, nil
}

func (s *Server) Reboot(ctx context.Context, req *nodev1.RebootRequest) (*nodev1.RebootResponse, error) {
	if err := s.afterChanges(ctx, req.Force, "reboot", s.RebootNode); err != nil {
		return nil, err
	}
	return &nodev1.RebootResponse{}, nil
}

func (s *Server) Shutdown(ctx context.Context, req *nodev1.ShutdownRequest) (*nodev1.ShutdownResponse, error) {
	if err := s.afterChanges(ctx, req.Force, "shut down", s.PowerOffNode); err != nil {
		return nil, err
	}
	return &nodev1.ShutdownResponse{}, nil
}

// rebootSoon reboots the node when the response has had time to reach the client.
func (s *Server) rebootSoon() { s.afterResponse(func() { goDown("reboot", s.RebootNode) }) }

// afterResponse calls f when the response has had time to reach the client.
func (s *Server) afterResponse(f func()) {
	if s.AfterResponse != nil {
		s.AfterResponse(f)
		return
	}
	time.AfterFunc(time.Second, f)
}

// name returns the node's name. It is the subject of the node certificate, which chalkctl issues
// for that name. chalkd stores the name nowhere else.
//   - In normal mode chalkd always serves its node certificate. A node without one, or with one
//     that has no name, is broken, and there is no fallback name.
//   - An install takes the name from the certificate in its header instead.
func (s *Server) name() (string, error) {
	if s.Certificate == nil {
		return "", errors.New("the node serves no node certificate, which names the node")
	}
	if leaf := s.Certificate.Current().Leaf; leaf != nil && leaf.Subject.CommonName != "" {
		return leaf.Subject.CommonName, nil
	}
	return "", errors.New("the node's node certificate names no node")
}

// nodeName returns the node's name for commands suggested in messages. If the node has none, it
// returns <node>, which chalkctl replaces with the name it was called with.
func (s *Server) nodeName() string {
	if name, err := s.name(); err == nil {
		return name
	}
	return "<node>"
}

func (s *Server) NodeName() string { return s.nodeName() }

func (s *Server) NodeCertificate() *NodeCertificate {
	if s.Certificate == nil {
		return nil
	}
	return s.Certificate
}

func (s *Server) Changes() sync.Locker { return &s.mu }

func (s *Server) Runner() tool.Runner { return s.Run }

func (s *Server) Slot() (string, error) { return s.Loader.Slot() }

// flavorName returns the image's flavor, or imageflavor.None if it has none.
func (s *Server) flavorName() string {
	if s.Flavor == "" {
		return imageflavor.None
	}
	return s.Flavor
}
