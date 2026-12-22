package chalkctl

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/agefile"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkctl/contexts"
	"github.com/chalkos-dev/chalkos/pkg/chalkd"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/chalkdtest"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	imagecontract "github.com/chalkos-dev/chalkos/pkg/contract"
	imageflavor "github.com/chalkos-dev/chalkos/pkg/flavor"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/nodeconfig"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
	sdkflavor "github.com/chalkos-dev/chalkos/pkg/sdk/flavor"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/uki/ukitest"
)

// testApp is a chalkctl with the test cluster's cluster files and a plaintext secrets file in a
// temporary directory.
type testApp struct {
	*app
	dir string
	// fleetFile is the path of the test cluster's cluster files in dir.
	fleetFile string
	secrets   clustersecrets.Secrets
	stdout    *bytes.Buffer
	stderr    *bytes.Buffer
	// prompts records what chalkctl asked on the terminal. answers are the replies, used in order.
	prompts []string
	answers []string
	// wrap, if set, wraps the handler of each request to a node that startNode serves. Tests use it
	// to change answers, like a network between chalkctl and the node. requests maps each procedure
	// to the addresses its requests came from. mu guards both.
	mu       sync.Mutex
	wrap     func(http.Handler) http.Handler
	requests map[string][]string
	// served maps the address of each node that startNode serves to the certificate it presents. mu
	// guards it. renewMaintenanceCertificate replaces a certificate, like a reboot in maintenance
	// mode.
	served map[string]*atomic.Pointer[tls.Certificate]
}

// setWrap sets the wrapper for the handlers of all nodes that startNode serves, including those
// already started.
func (ta *testApp) setWrap(wrap func(http.Handler) http.Handler) {
	ta.mu.Lock()
	defer ta.mu.Unlock()
	ta.wrap = wrap
}

// remotes returns the addresses that requests for the procedure came from, one for each request, in
// order.
func (ta *testApp) remotes(procedure string) []string {
	ta.mu.Lock()
	defer ta.mu.Unlock()
	return slices.Clone(ta.requests[procedure])
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	return newTestAppAt(t, time.Now())
}

// newTestAppAt is newTestApp with secrets generated at the time now.
func newTestAppAt(t *testing.T, now time.Time) *testApp {
	t.Helper()
	// Otherwise a developer's $CHALKOSCONTEXT would choose the cluster for the tests.
	t.Setenv(contexts.Env, "")
	dir := t.TempDir()
	// Make sure that age identities are only found in the test's home and config directories.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	for _, env := range []string{agefile.KeyEnv, agefile.KeyCmdEnv, agefile.KeyFileEnv, agefile.SSHKeyFileEnv, agefile.SSHKeyCmdEnv} {
		t.Setenv(env, "")
	}
	secrets := secretstest.Cluster(t, "lab", now)
	data, _ := secrets.Encode()
	writeFile(t, filepath.Join(dir, "secrets.json"), string(data))
	ta := &testApp{dir: dir, fleetFile: writeFleet(t, dir), secrets: secrets, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	ta.app = &app{
		stdin:  strings.NewReader(""),
		stdout: ta.stdout,
		stderr: ta.stderr,
		home:   dir,
		// The test has its own contexts, in a config directory that starts empty.
		configDir: filepath.Join(dir, "xdg", "chalkos"),
		// A node accepts a token equal to its current one only from the executor that sent it, so
		// the name must be fixed.
		executor: "chalkctl/test@host#0000",
	}
	ta.readSecret = func(_ context.Context, prompt string) ([]byte, error) {
		ta.prompts = append(ta.prompts, prompt)
		if len(ta.answers) == 0 {
			return nil, errNoTerminal
		}
		answer := ta.answers[0]
		ta.answers = ta.answers[1:]
		return []byte(answer), nil
	}
	return ta
}

// setContext writes the context called name to the test app's config file and makes it the current
// one.
func (ta *testApp) setContext(t *testing.T, name string, x contexts.Context) {
	t.Helper()
	cfg, err := contexts.Load(ta.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(name, x); err != nil {
		t.Fatal(err)
	}
	cfg.Current = name
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readSecrets reads the test cluster's secrets file.
func (ta *testApp) readSecrets(t *testing.T) clustersecrets.Secrets {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ta.dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := clustersecrets.Read(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// saveSecrets writes ta.secrets to the test cluster's secrets file.
func (ta *testApp) saveSecrets(t *testing.T) {
	t.Helper()
	data, err := ta.secrets.Encode()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(ta.dir, "secrets.json"), string(data))
}

// readOnlySecrets copies the test cluster's secrets file into a directory that chalkctl cannot
// write, like the Nix store, and returns the path. Neither the file nor its lock can be created
// there.
func readOnlySecrets(t *testing.T, ta *testApp) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ta.dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	writeFile(t, path, string(data))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	return path
}

// changeSecrets changes the test cluster's secrets file, as if another command had done it.
func (ta *testApp) changeSecrets(t *testing.T, change func(s *clustersecrets.Secrets) error) {
	t.Helper()
	changeSecretsAt(t, filepath.Join(ta.dir, "secrets.json"), change)
}

// changeSecretsAt applies change to the plaintext secrets file at path.
func changeSecretsAt(t *testing.T, path string, change func(s *clustersecrets.Secrets) error) {
	t.Helper()
	s := readSecretsAt(t, path)
	if err := change(&s); err != nil {
		t.Fatal(err)
	}
	data, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
}

// args appends the flags that point chalkctl at the test cluster and the node's address.
func (ta *testApp) args(cmd []string, addr string) []string {
	return append(cmd, "--file", ta.fleetFile, "--address", addr)
}

// writeNode replaces n1's file with the given documents.
func (ta *testApp) writeNode(t *testing.T, docs ...string) {
	t.Helper()
	writeFile(t, filepath.Join(ta.dir, "nodes", "n1.yaml"), strings.Join(docs, "---\n"))
}

// configVersion returns the version of n1's config in the cluster files.
func (ta *testApp) configVersion(t *testing.T) string {
	t.Helper()
	return fleetVersion(t, ta.fleetFile)
}

// identity returns n1's identity, computed from its config and image in the cluster files.
func (ta *testApp) identity(t *testing.T) identity.Identity {
	t.Helper()
	c, err := ta.loadAt(context.Background(), ta.fleetFile)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := c.config("n1")
	if err != nil {
		t.Fatal(err)
	}
	ct, err := c.imageContractOf("n1")
	if err != nil {
		t.Fatal(err)
	}
	d, err := sdk.Check(context.Background(), ct, nc.Name, nc.Documents)
	if err != nil {
		t.Fatal(err)
	}
	return d.Identity
}

// startNode serves s as a node with the test cluster's cluster CA and returns its address. In
// normal mode the node has a certificate for n1, from which chalkd also takes the node's name.
func (ta *testApp) startNode(t *testing.T, s *chalkd.Server) string {
	t.Helper()
	node := sdktest.Serve(t, s, ta.secrets.CA.Current.CertKey(), secretstest.NodeIssuer(t, ta.secrets), "n1", ta.recordingWrap())
	ta.mu.Lock()
	defer ta.mu.Unlock()
	if ta.served == nil {
		ta.served = map[string]*atomic.Pointer[tls.Certificate]{}
	}
	ta.served[node.Addr] = node.Served
	return node.Addr
}

// recordingWrap returns a wrapper that records the remote address of each request by procedure, for
// remotes. It also applies ta.wrap. That is read again for each request, so setWrap also works
// after the node has started.
func (ta *testApp) recordingWrap() func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			procedure := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			ta.mu.Lock()
			if ta.requests == nil {
				ta.requests = map[string][]string{}
			}
			ta.requests[procedure] = append(ta.requests[procedure], r.RemoteAddr)
			wrap := ta.wrap
			ta.mu.Unlock()
			if wrap != nil {
				wrap(h).ServeHTTP(w, r)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
}

// renewMaintenanceCertificate gives the node at addr a new self-signed certificate and returns its
// fingerprint. chalkd creates such a certificate when it boots in maintenance mode.
func (ta *testApp) renewMaintenanceCertificate(t *testing.T, addr string) string {
	t.Helper()
	cert, err := pki.SelfSigned("chalkd", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert.Certificate), []byte(cert.Key))
	if err != nil {
		t.Fatal(err)
	}
	ta.mu.Lock()
	defer ta.mu.Unlock()
	ta.served[addr].Store(&pair)
	return pki.Fingerprint(pair.Certificate[0])
}

// installedNode returns a chalkd in normal mode whose STATE has the identity recorded. If recorded
// is nil, it has the test node's current identity.
func installedNode(t *testing.T, ta *testApp, recorded []byte) (*chalkd.Server, *fakeRunner) {
	t.Helper()
	if recorded == nil {
		recorded, _ = json.Marshal(ta.identity(t))
	}
	root := t.TempDir()
	r := &fakeRunner{}
	s := &chalkd.Server{
		Mode:  nodev1.Mode_MODE_NORMAL,
		Paths: chalkd.PathsUnder(root),
		Run:   r,
		Host:  storage.Host{SysRoot: filepath.Join(root, "sys"), UdevRoot: filepath.Join(root, "udev"), DevRoot: filepath.Join(root, "dev")},
	}
	// A reboot gives the node a new boot ID, but the node stays up. The error from StayUp releases
	// chalkd's change lock, as if the node failed to go down.
	s.Paths.BootID = filepath.Join(root, "boot_id")
	var boots atomic.Int64
	writeFile(t, s.Paths.BootID, "boot-0\n")
	s.RebootNode = func() error {
		if err := os.WriteFile(s.Paths.BootID, fmt.Appendf(nil, "boot-%d\n", boots.Add(1)), 0o600); err != nil {
			return err
		}
		return sdktest.StayUp()
	}
	s.Loader = nodeconfig.LoaderUnder(root)
	s.Loader.Render.Run = outputs.Direct{}
	s.Loader.SetHostname = func(string) error { return nil }
	writeFile(t, s.Paths.OSRelease, "IMAGE_ID=chalkos\nIMAGE_VERSION=\"\"\nCHALKOS_IMAGE=test-metal\nCHALKOS_PLATFORM=metal\n")
	// The node runs the image with the root hash abab…, and that image's slot contains only the
	// identity.
	writeFile(t, s.Paths.Cmdline, "init=/x usrhash="+strings.Repeat("ab", 32)+"\n")
	// The ESP contains the UKI the node booted, without a boot counter. The boot is therefore found
	// healthy, as after an install.
	writeFile(t, filepath.Join(s.Paths.ESP, "EFI", "Linux", "chalkos_1.efi"), string(ukitest.UKI(map[string]string{"IMAGE_ID": "chalkos", "IMAGE_VERSION": ""}, "init=/x usrhash="+strings.Repeat("ab", 32))))
	if err := slot.Write(slotOf(t, s), slot.Stored{Identity: recorded}); err != nil {
		t.Fatal(err)
	}
	section, _ := json.Marshal(ta.identity(t).Storage)
	writeFile(t, filepath.Join(s.Paths.StateDir, "storage", "storage.json"), string(section))
	// The storage rules compare the config with the section recorded in STATE.
	sdktest.WriteContract(t, s, imagecontract.FactsFile, `{"recorded": {"file": "`+filepath.Join(s.Paths.StateDir, "storage", "storage.json")+`"}}`)
	writeFile(t, s.Paths.MountInfo, "41 30 253:1 / /var rw - ext4 /dev/mapper/var rw\n")
	s.Flavor = imageflavor.None
	writeEffects(t, s)
	return s, r
}

// writeEffects writes the effects that the test image declares, taken from chalkdtest.Effects. The
// node carries them out.
func writeEffects(t *testing.T, s *chalkd.Server) {
	t.Helper()
	data, err := json.Marshal(chalkdtest.Effects(t))
	if err != nil {
		t.Fatal(err)
	}
	sdktest.WriteContract(t, s, imagecontract.EffectsFile, string(data))
}

// slotOf returns the directory of the running image's config slot, for a node made by
// installedNode.
func slotOf(t *testing.T, s *chalkd.Server) string {
	t.Helper()
	dir, err := s.Loader.Slot()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// fakeRunner records the commands it is asked to run and returns no output. There are two
// exceptions: systemctl's list of failed units returns failedUnits, which a test must set before
// the node serves, and a command with the argument fail returns an error. It needs a lock because a
// trial's deadline runs commands concurrently with requests.
type fakeRunner struct {
	mu          sync.Mutex
	calls       []string
	failedUnits string
	fail        string
}

// setFail makes commands with the given argument fail from now on. With "" no command fails.
func (f *fakeRunner) setFail(arg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = arg
}

func (f *fakeRunner) Exec(_ context.Context, c tool.Cmd) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := c.String()
	f.calls = append(f.calls, cmd)
	switch {
	case f.fail != "" && slices.Contains(c.Args, f.fail):
		return nil, errors.New(cmd + " failed")
	case strings.HasPrefix(cmd, "systemctl list-units --state=failed"):
		return []byte(f.failedUnits), nil
	}
	return nil, nil
}

// changes returns the commands the node ran, without those of a Status call, which reads the failed
// units and the clock. Taking a fencing token calls Status but changes nothing.
func (f *fakeRunner) changes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.calls), func(c string) bool {
		return strings.HasPrefix(c, "systemctl list-units --state=failed") || c == "chronyc -n -c tracking"
	})
}

// run runs chalkctl with args and the test's streams, and returns the command's error.
func (a *app) run(ctx context.Context, args []string) error {
	a.args = args
	root := newCommand(a)
	root.SetArgs(args)
	root.SetIn(a.stdin)
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	return root.ExecuteContext(ctx)
}

// run is like app.run but adds --secrets with the test cluster's secrets file. It does so only if
// the command has the flag, the file exists, and args contain neither --secrets nor --client.
func (ta *testApp) run(ctx context.Context, args []string) error {
	return ta.app.run(ctx, ta.withSecrets(args))
}

// withSecrets returns args with the --secrets flag that run adds, if any.
func (ta *testApp) withSecrets(args []string) []string {
	path := filepath.Join(ta.dir, "secrets.json")
	if _, err := os.Stat(path); err != nil {
		return args
	}
	ta.app.args = args
	cmd, _, err := newCommand(ta.app).Find(args)
	if err != nil || cmd.Flags().Lookup("secrets") == nil || cmd.Annotations[ownContextAnnotation] != "" {
		return args
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		for _, flag := range []string{"--secrets", "--client"} {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return args
			}
		}
	}
	return append(slices.Clone(args), "--secrets", path)
}

// anyRotation returns the rotation recorded in the secrets.
func anyRotation(s clustersecrets.Secrets) *clustersecrets.Rotation { return s.Rotation }

// chalktest is chalkctl's plugin for the chalktest flavor of the test images. It is for tests in
// which some nodes act for the others. A node whose name begins with cp is a coordinator and has
// the node issuer. Every node that reports this flavor in its Info is a member.
type chalktest struct{}

func (chalktest) Flavor() sdkflavor.Flavor { return chalktestFlavor{} }

// chalktestFlavor is the SDK flavor of the chalktest plugin.
type chalktestFlavor struct{}

var (
	_ sdkflavor.Roles             = chalktestFlavor{}
	_ sdkflavor.NodeIssuerHolders = chalktestFlavor{}
)

func (chalktestFlavor) Name() string { return secretstest.Flavor }

// chalktestRole returns the role of the node called node.
func chalktestRole(node string) sdkflavor.Role {
	if strings.HasPrefix(node, "cp") {
		return sdkflavor.Role{Names: []string{"coordinator"}, Coordinator: true}
	}
	return sdkflavor.Role{Names: []string{"member"}}
}

func (chalktestFlavor) DeclaredRole(_ sdkflavor.Cluster, node string) (sdkflavor.Role, error) {
	return chalktestRole(node), nil
}

func (chalktestFlavor) ObservedRole(ctx context.Context, conn *client.Conn) (sdkflavor.Role, error) {
	info, err := conn.Info(ctx, &nodev1.InfoRequest{})
	if err != nil {
		return sdkflavor.Role{}, err
	}
	r := chalktestRole(info.GetNodeName())
	r.Member = true
	return r, nil
}

func (chalktestFlavor) NodeIssuerHolders(c sdkflavor.Cluster) []string {
	return slices.DeleteFunc(slices.Clone(c.NodeNames()), func(name string) bool { return !strings.HasPrefix(name, "cp") })
}
