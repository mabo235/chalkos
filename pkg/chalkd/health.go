package chalkd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/poll"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/systemctl"
	"github.com/chalkos-dev/chalkos/pkg/uki"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// Health decides whether a boot of the node is healthy. A new image is only blessed after a healthy
// boot. chalkd must serve, the node's identity must be applied, no unit may have failed, and the
// required units must run. The node health hooks in the image's descriptor, if there are any, run
// last.
type Health struct {
	Run tool.Runner
	// Chalkd is the address where chalkd serves.
	Chalkd string
	// NodeCertificate is the file with the node's certificate and key. The check presents it to
	// chalkd, because handshakes without a client certificate would fill chalkd's log with
	// refusals.
	NodeCertificate string
	// ESP, EFIVars and Cmdline are read to decide whether to reboot after an unhealthy boot.
	ESP, EFIVars, Cmdline string
	// Record is the file that keeps the journal of a boot that was not found healthy.
	Record string
	// Started is when the container started. The record then keeps the journal since that time. On
	// other platforms it is zero, and the record keeps the journal of the boot.
	Started time.Time
	// IgnoreUnits are units whose failure does not count in the common checks.
	IgnoreUnits []string
	// RequireUnits are units that must be active for the boot to be healthy, such as a flavor's
	// services. The check keeps waiting while one of them is starting.
	RequireUnits []string
	// Interval is the time between two checks while waiting. Zero means five seconds.
	Interval time.Duration
	// FlavorName is the image's flavor, and Hooks are its node health hooks. They run after the
	// other checks passed. RunHook runs one of them and logs an OK answer unless quiet is set.
	FlavorName string
	Hooks      []NodeHook
	RunHook    func(ctx context.Context, h NodeHook, quiet bool) (*hookv1.RunResponse, error)
	// recent is the last run of Hooks, which CheckRecent reuses. It is nil without hooks.
	recent *hookRun

	// setup runs before the node health hooks of each check until it has succeeded once. mu guards
	// setup and the fields it sets.
	mu    sync.Mutex
	setup func() error
}

// recentHooks is how long CheckRecent reuses an answer of the node health hooks.
const recentHooks = 10 * time.Second

// hookRun lets concurrent callers share one run of the node health hooks. It keeps the answer for
// recentHooks.
type hookRun struct {
	mu sync.Mutex
	// done is closed when the current run ends. It is nil when none runs.
	done chan struct{}
	err  error
	at   time.Time
}

// answer returns the result of a run that ended less than recentHooks ago, else of the current run,
// else of a new one. If the context of the caller that started a run ends, that caller gets the
// context's error and the result is not kept. A caller that waited for that run then starts a new
// one.
func (r *hookRun) answer(ctx context.Context, run func(context.Context) error) error {
	r.mu.Lock()
	for r.done != nil {
		done := r.done
		r.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		r.mu.Lock()
	}
	if !r.at.IsZero() && time.Since(r.at) < recentHooks {
		defer r.mu.Unlock()
		return r.err
	}
	done := make(chan struct{})
	r.done = done
	r.mu.Unlock()
	err := run(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = nil
	close(done)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.err, r.at = err, time.Now()
	return err
}

// NodeHook is a node health hook in the image's descriptor, with its arguments for this node.
type NodeHook struct {
	Name string
	Args *structpb.Struct
}

// UseNodeHooks makes h run the node health hooks of the image's orchestration bundle b on s. Their
// arguments are evaluated for the node called node. Without such hooks in the bundle, h does not
// change.
func (h *Health) UseNodeHooks(s *Server, b *orchestration.Bundle, node string) error {
	steps := b.NodeHealth()
	if len(steps) == 0 {
		return nil
	}
	c, err := orchestration.Compile(b)
	if err != nil {
		return err
	}
	vars := map[string]any{"node": map[string]any{"name": node}, "target": map[string]any{"name": node}}
	hooks := make([]NodeHook, 0, len(steps))
	for _, st := range steps {
		args := map[string]any{}
		for name, expr := range st.Args {
			if args[name], err = c.Eval(orchestration.PlaceNodeHealth, expr, vars); err != nil {
				return fmt.Errorf("node health hook %s's argument %s: %w", st.Hook, name, err)
			}
		}
		in, err := structpb.NewStruct(args)
		if err != nil {
			return fmt.Errorf("node health hook %s's arguments: %w", st.Hook, err)
		}
		hooks = append(hooks, NodeHook{Name: st.Hook, Args: in})
	}
	h.FlavorName, h.Hooks, h.recent = b.Descriptor.Flavor, hooks, &hookRun{}
	h.RunHook = func(ctx context.Context, hook NodeHook, quiet bool) (*hookv1.RunResponse, error) {
		return s.RunNodeHealthHook(ctx, node, hook, quiet)
	}
	return nil
}

// NodeHooksAtCheck makes h set up the node health hooks at its next check, as UseNodeHooks does.
// load reads the bundle, whose hook table must also be s's HookTable. The node's name comes from
// its certificate.
//
// Until the setup succeeds, each check reports the boot as not healthy yet, with the error. A node
// certificate that is written late is therefore waited for. If the hooks can never be set up, the
// boot fails at the deadline with the error in its record.
func (h *Health) NodeHooksAtCheck(s *Server, load func() (*orchestration.Bundle, error)) {
	h.setup = func() error {
		b, err := load()
		if err != nil {
			return fmt.Errorf("the node health hooks: %w", err)
		}
		if len(b.NodeHealth()) == 0 {
			return nil
		}
		name, err := NodeNameOf(h.NodeCertificate)
		if err != nil {
			return fmt.Errorf("the node health hooks: %w", err)
		}
		if err := h.UseNodeHooks(s, b, name); err != nil {
			return fmt.Errorf("the node health hooks: %w", err)
		}
		return nil
	}
}

// setUp runs setup until it has succeeded once.
func (h *Health) setUp() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setup == nil {
		return nil
	}
	if err := h.setup(); err != nil {
		return err
	}
	h.setup = nil
	return nil
}

// DefaultHealth checks the node's own services.
func DefaultHealth() *Health {
	paths := DefaultPaths()
	return &Health{
		Run:             tool.ExecRunner{},
		Chalkd:          "127.0.0.1:50000",
		NodeCertificate: filepath.Join(paths.StateDir, installstate.Dir, installstate.NodeCertificateFile),
		ESP:             paths.ESP,
		EFIVars:         paths.EFIVars,
		Cmdline:         paths.Cmdline,
		Record:          paths.FailedBoot,
		Started:         containerStarted(platform.Container(), paths.BootID),
	}
}

// Check returns nil when the node is healthy, or an error that says what is not.
func (h *Health) Check(ctx context.Context) error {
	return h.check(ctx, nil, false)
}

// CheckIgnoring is like Check but also ignores the given units, which a config's trial uses.
func (h *Health) CheckIgnoring(ctx context.Context, ignore []string) error {
	return h.check(ctx, ignore, false)
}

// CheckRecent is the Check for Status, which clients poll. The answer of the node health hooks may
// be up to recentHooks old, concurrent callers share one run, and an OK answer is not logged.
func (h *Health) CheckRecent(ctx context.Context) error {
	return h.check(ctx, nil, true)
}

// check runs the checks. It ignores the units in ignore as well as those the image ignores. With
// recent, the node health hooks answer as described for CheckRecent.
func (h *Health) check(ctx context.Context, ignore []string, recent bool) error {
	if err := h.chalkdServes(ctx); err != nil {
		return err
	}
	if err := h.applied(ctx, ignore); err != nil {
		return err
	}
	if err := h.required(ctx); err != nil {
		return err
	}
	if err := h.setUp(); err != nil {
		return err
	}
	if recent && h.recent != nil {
		return h.recent.answer(ctx, func(ctx context.Context) error { return h.nodeHooks(ctx, true) })
	}
	return h.nodeHooks(ctx, false)
}

// nodeHooks runs the flavor's node health hooks in order. With quiet, OK answers are not logged. A
// hook that answers RETRY is asked again after the delay it returns. DENIED fails the boot at once.
func (h *Health) nodeHooks(ctx context.Context, quiet bool) error {
	for _, hook := range h.Hooks {
		name := h.FlavorName + "/" + hook.Name
		resp, err := h.RunHook(ctx, hook, quiet)
		if err != nil {
			return fmt.Errorf("health check %s: %w", name, err)
		}
		switch resp.Result {
		case hookv1.RunResponse_RESULT_OK:
		case hookv1.RunResponse_RESULT_RETRY:
			return poll.Later{After: resp.RetryAfter.AsDuration(), Err: fmt.Errorf("health check %s: %s", name, resp.Message)}
		default:
			return poll.Permanent{Err: fmt.Errorf("health check %s DENIED %s/%s %q", name, resp.Reason.GetDomain(), resp.Reason.GetReason(), resp.Message)}
		}
	}
	return nil
}

// NodeNameOf returns the name of the node whose certificate and key are in file.
func NodeNameOf(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read the node certificate: %w", err)
	}
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return "", fmt.Errorf("the node certificate: %w", err)
	}
	if cert.Leaf.Subject.CommonName == "" {
		return "", errors.New("the node certificate names no node")
	}
	return cert.Leaf.Subject.CommonName, nil
}

// chalkdServes checks that chalkd completes a TLS handshake with the node's certificate, so the
// node can be reached and managed. The check presents the same certificate as its client
// certificate. Otherwise chalkd would log a refused handshake every few seconds.
func (h *Health) chalkdServes(ctx context.Context) error {
	data, err := os.ReadFile(h.NodeCertificate)
	if err != nil {
		return fmt.Errorf("read the node certificate: %w", err)
	}
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return fmt.Errorf("the node certificate: %w", err)
	}
	cfg := &tls.Config{
		// The certificate is compared with the node's own below.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{cert},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, cert.Certificate[0]) {
				return errors.New("the server does not present the node's certificate")
			}
			return nil
		},
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: cfg}
	conn, err := d.DialContext(ctx, "tcp", h.Chalkd)
	if err != nil {
		return fmt.Errorf("chalkd does not serve: %w", err)
	}
	return conn.Close()
}

// applied checks that the node's config was applied and that no unit of the boot failed. Those are
// the units that multi-user.target or sysinit.target pull in, and their dependencies. Jobs started
// by a timer or socket may fail at any time and do not count. Units the image ignores do not count
// either.
func (h *Health) applied(ctx context.Context, ignore []string) error {
	if _, err := systemctl.IsActive(ctx, h.Run, "chalkos-config.service"); err != nil {
		return errors.New("the config was not applied")
	}
	failedUnits, err := systemctl.FailedUnits(ctx, h.Run)
	if err != nil {
		return fmt.Errorf("list failed units: %w", err)
	}
	if len(failedUnits) == 0 {
		return nil
	}
	boot, err := systemctl.Dependencies(ctx, h.Run, "multi-user.target", "sysinit.target")
	if err != nil {
		return fmt.Errorf("list the units of the boot: %w", err)
	}
	failedUnits = slices.DeleteFunc(failedUnits, func(u string) bool {
		return !slices.Contains(boot, u) || slices.Contains(h.IgnoreUnits, u) || slices.Contains(ignore, u)
	})
	if len(failedUnits) > 0 {
		return fmt.Errorf("units failed: %s", strings.Join(failedUnits, ", "))
	}
	return nil
}

// required checks that every unit the image requires is active. For a unit that is not, the error
// has its state and its last status text. A Type=notify service uses that text to say what it waits
// for.
func (h *Health) required(ctx context.Context) error {
	if len(h.RequireUnits) == 0 {
		return nil
	}
	states, err := systemctl.Show(ctx, h.Run, h.RequireUnits, "Id", "ActiveState", "StatusText")
	if err != nil {
		return fmt.Errorf("read the units the image requires: %w", err)
	}
	var not []string
	for i, unit := range h.RequireUnits {
		var st map[string]string
		if i < len(states) {
			st = states[i]
		}
		if st["ActiveState"] == "active" {
			continue
		}
		state := cmp.Or(st["ActiveState"], "unknown")
		if text := st["StatusText"]; text != "" {
			state += fmt.Sprintf(" (%q)", text)
		}
		not = append(not, unit+" is "+state)
	}
	if len(not) > 0 {
		return fmt.Errorf("units the image requires are not active: %s", strings.Join(not, ", "))
	}
	return nil
}

// Wait checks until the node is healthy or the timeout has passed. After an unhealthy boot it may
// reboot the node. It does so only if the boot loader counts this boot and a reboot makes progress,
// either to another try of this image or to the image it falls back to. The checks stop at the
// timeout, so that Wait can decide before systemd's own timeout stops the health check.
func (h *Health) Wait(ctx context.Context, timeout time.Duration) error {
	interval := h.Interval
	if interval == 0 {
		interval = 5 * time.Second
	}
	var last string
	var denied bool
	err := poll.Until(ctx, "", timeout, interval, func(ctx context.Context) error {
		err := h.Check(ctx)
		if err != nil && err.Error() != last {
			last = err.Error()
			log.Printf("not healthy yet: %v", err)
		}
		_, denied = errors.AsType[poll.Permanent](err)
		return err
	})
	switch {
	case err == nil:
		log.Print("the node is healthy")
		h.forgetFailedBoot()
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case denied:
		// A node health hook denied the boot, so waiting longer does not help.
		return h.unhealthy(ctx, err)
	}
	return h.unhealthy(ctx, fmt.Errorf("the node did not become healthy within %v: %s", timeout, last))
}

// Stopped handles a health check that ended without a decision, because it crashed or systemd
// stopped it at its timeout. result and status are $SERVICE_RESULT and $EXIT_STATUS, which systemd
// sets for ExecStopPost=. A check that succeeded or failed with status 1 has already decided.
//
// Like Wait, it records the unhealthy boot and reboots only if that makes progress. A boot with
// nothing to fall back to therefore never ends in a reboot loop.
func (h *Health) Stopped(ctx context.Context, result, status string) error {
	if result == "" || result == "success" || result == "exit-code" && status == "1" {
		return nil
	}
	return h.unhealthy(ctx, fmt.Errorf("the health check ended before it decided: %s, status %s", result, status))
}

// unhealthy records a boot that was not found healthy. It reboots the node if that makes progress
// in the boot loader's order.
func (h *Health) unhealthy(ctx context.Context, err error) error {
	h.record(ctx, err)
	reboot, why := h.rebootHelps()
	if !reboot {
		log.Printf("%v; not rebooting: %s", err, why)
		return err
	}
	log.Printf("%v; rebooting: %s", err, why)
	if _, rerr := tool.Run(ctx, h.Run, "systemctl", "reboot", "--no-block"); rerr != nil {
		return fmt.Errorf("%w; the reboot failed: %v", err, rerr)
	}
	return err
}

// booted returns the entry the node booted and the root hash of the store it runs.
func (h *Health) booted() (esp.Entry, []byte, error) {
	running, err := uki.RunningHash(h.Cmdline)
	if err != nil {
		return esp.Entry{}, nil, err
	}
	entries, err := esp.Entries(h.ESP)
	if err != nil {
		return esp.Entry{}, running, err
	}
	booted, err := upgrade.Booted(entries, h.EFIVars, running)
	return booted, running, err
}

// rebootHelps reports whether a reboot after an unhealthy boot makes progress to another try or
// image. The string is the reason.
func (h *Health) rebootHelps() (bool, string) {
	entries, err := esp.Entries(h.ESP)
	if err != nil {
		return false, err.Error()
	}
	running, err := uki.RunningHash(h.Cmdline)
	if err != nil {
		return false, err.Error()
	}
	return upgrade.RebootHelps(entries, h.EFIVars, running)
}

// forgetFailedBoot removes the record of a failed boot after a counted boot was found healthy. The
// node keeps that image from now on, and the record is about an earlier one.
func (h *Health) forgetFailedBoot() {
	booted, _, err := h.booted()
	if err != nil || booted.TriesLeft < 0 {
		return
	}
	if err := os.Remove(h.Record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("remove the record of a failed boot: %v", err)
	}
}

// recordLines is how many journal lines are kept of a failed boot.
const recordLines = 30

// record stores the failure and the journal lines of chalkd and the health check from this boot in
// a file on VAR. The image the node falls back to can read them there. It could not find them in
// the journal, because the read-only image gets a new machine ID at every boot, and the journal is
// kept per machine ID. The record starts with the root hash of the boot's store and the generation
// of its entry. The generation stays the same while the boot loader counts the entry.
func (h *Health) record(ctx context.Context, failure error) {
	booted, running, _ := h.booted()
	args := append(thisBoot(h.Started), "--no-pager", "--output=short-iso", "--lines="+strconv.Itoa(recordLines), "--unit=chalkd.service", "--unit=chalkos-health.service")
	out, err := tool.Run(ctx, h.Run, "journalctl", args...)
	text := recordHeader(running, booted.Generation) + "\n" + string(out)
	if err != nil {
		text += fmt.Sprintf("the journal could not be read: %v\n", err)
	}
	text += failure.Error() + "\n"
	if err := atomicfile.WriteFile(h.Record, []byte(text), 0o600); err != nil {
		log.Printf("record the failed boot: %v", err)
	}
}
