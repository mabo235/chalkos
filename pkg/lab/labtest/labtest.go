// Package labtest is a harness for end-to-end tests that boot chalkos images in chalklab VMs, for
// chalkos itself and for flavors. Setup prepares a test run. Other functions start VMs with the
// test firmware and a TPM, create labs through chalklab, run chalkctl, and wait for conditions.
//
// The tests get their inputs from environment variables. chalkosLib.e2eCheck sets them for a
// flavor's check, and nix/checks/e2e.nix for chalkos's own checks:
//
//   - CHALKLAB_OVMF_CODE and CHALKLAB_OVMF_VARS: the firmware;
//   - CHALKLAB_CHALKLAB and CHALKLAB_CHALKCTL: the programs;
//   - CHALKLAB_SECRETS: the secrets file;
//   - CHALKLAB_FIXTURES: the directory of the fixtures;
//   - one variable for each image directory.
//
// A test is skipped if a variable it needs is not set (RequireEnv).
package labtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/lab"
)

// FixtureImagesFile is a file in the directory of the fixtures. It maps each place where the
// fixtures expect an image to the variable with the image directory to link there.
const FixtureImagesFile = "images.json"

// FixtureSecretsFile is the link to the secrets file CHALKLAB_SECRETS in the copy of the fixtures.
// A lab's Cluster refers to it in spec.secrets.file, relative to its cluster file.
const FixtureSecretsFile = "secrets.json"

// Setup prepares a test run. Call it from TestMain before m.Run. It denies io_uring to the QEMU
// processes of the tests, like chalklab. It copies CHALKLAB_FIXTURES to a new directory, links the
// image directories where the fixtures' images.json says, and links CHALKLAB_SECRETS as
// secrets.json unless the fixtures have that file. It returns the path of the copy, which is empty
// without CHALKLAB_FIXTURES, and a function that removes it.
func Setup() (fixtures string, cleanup func(), err error) {
	if err := lab.DenyIOURing(); err != nil {
		return "", nil, err
	}
	dir, err := copyFixtures()
	if err != nil {
		return "", nil, err
	}
	return dir, func() {
		if dir != "" {
			os.RemoveAll(dir)
		}
	}, nil
}

// copyFixtures copies the fixtures to a new directory and links the image directories there, so
// that chalkctl can read both. If it fails, it removes the copy.
func copyFixtures() (dir string, err error) {
	src := os.Getenv("CHALKLAB_FIXTURES")
	if src == "" {
		return "", nil
	}
	data, err := os.ReadFile(filepath.Join(src, FixtureImagesFile))
	if err != nil {
		return "", err
	}
	var images map[string]string
	if err := json.Unmarshal(data, &images); err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Join(src, FixtureImagesFile), err)
	}
	if dir, err = os.MkdirTemp("", "chalkos-fixtures-"); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
			dir = ""
		}
	}()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		return "", err
	}
	// Remove images directories from the copy. They may have links that were made to validate the
	// fixtures by hand. The environment says which images to use.
	stale, err := filepath.Glob(filepath.Join(dir, "*", "images"))
	if err != nil {
		return "", err
	}
	for _, d := range stale {
		if err := os.RemoveAll(d); err != nil {
			return "", err
		}
	}
	for link, env := range images {
		target := os.Getenv(env)
		if target == "" {
			continue
		}
		path := filepath.Join(dir, link)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.Symlink(target, path); err != nil {
			return "", err
		}
	}
	secrets := filepath.Join(dir, FixtureSecretsFile)
	if target := os.Getenv("CHALKLAB_SECRETS"); target != "" {
		if _, err := os.Lstat(secrets); errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(target, secrets); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}

// RequireEnv skips the test if one of the variables is not set.
func RequireEnv(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if os.Getenv(name) == "" {
			t.Skipf("%s not set", name)
		}
	}
}

// VMDir returns a directory with a short path, because the paths of Unix sockets are limited to 108
// bytes. If the test fails, the directory is kept and the end of the console log is logged. The
// latter helps in the Nix sandbox, where the directory cannot be accessed afterwards.
func VMDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("kept VM directory %s", dir)
			LogConsoleTail(t, filepath.Join(dir, "console.log"), 200)
			return
		}
		os.RemoveAll(dir)
	})
	return dir
}

// terminalControl matches everything on a serial console that is not text: escape sequences from
// the firmware and systemd, and carriage returns. Nix's build log shows a line that ends with a
// carriage return as empty.
var terminalControl = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b[]P^_X][^\x1b\x07]*(\x07|\x1b\\)?|\x1b[ -~]|\r`)

// LogConsoleTail logs the last n lines of the console log at path, without terminal control
// sequences.
func LogConsoleTail(t testing.TB, path string, n int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	text := terminalControl.ReplaceAllString(string(data), "")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	t.Logf("last %d lines of %s:\n%s", len(lines), path, strings.Join(lines, "\n"))
}

// StartVM starts a VM in dir with the firmware variables vars and the disks, like BootVM.
func StartVM(t *testing.T, dir, vars string, disks ...lab.VMDisk) *lab.VM {
	t.Helper()
	return BootVM(t, lab.VMConfig{Dir: dir, FirmwareVars: vars, Disks: disks})
}

// BootVM starts a VM with the test firmware and a TPM. It has 2 GiB of memory unless c sets another
// amount.
func BootVM(t testing.TB, c lab.VMConfig) *lab.VM {
	t.Helper()
	c.Name = "node"
	c.FirmwareCode = os.Getenv("CHALKLAB_OVMF_CODE")
	if c.MemoryMB == 0 {
		c.MemoryMB = 2048
	}
	c.CPUs = 2
	c.TPM = true
	return StartVMConfig(t, c)
}

// StartVMConfig starts a VM with exactly the configuration c, which a test made from that of
// another VM. The VM is stopped when the test ends.
func StartVMConfig(t testing.TB, c lab.VMConfig) *lab.VM {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	vm, err := lab.StartVM(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Stop() })
	return vm
}

// Poll calls check at each interval until it succeeds or timeout has passed. It returns the last
// error of check.
func Poll(timeout, interval time.Duration, check func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(interval)
	}
}

// WaitFor calls check every 5 seconds and fails the test if it has not succeeded within timeout.
func WaitFor(t *testing.T, timeout time.Duration, what string, check func() error) {
	t.Helper()
	if err := Poll(timeout, 5*time.Second, check); err != nil {
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

// RunLogged runs cmd and logs its arguments and output.
func RunLogged(t testing.TB, cmd *exec.Cmd) (string, error) {
	t.Helper()
	out, err := cmd.CombinedOutput()
	t.Logf("%s %s:\n%s", filepath.Base(cmd.Path), strings.Join(cmd.Args[1:], " "), out)
	return string(out), err
}

// Chalkctl runs CHALKLAB_CHALKCTL with args for at most ten minutes and logs its output.
func Chalkctl(t testing.TB, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return ChalkctlContext(ctx, t, args...)
}

// ChalkctlContext is like Chalkctl but also ends with ctx.
func ChalkctlContext(ctx context.Context, t testing.TB, args ...string) (string, error) {
	t.Helper()
	return RunLogged(t, exec.CommandContext(ctx, os.Getenv("CHALKLAB_CHALKCTL"), args...))
}

// ConsoleFont returns the console font of the images, CHALKLAB_CONSOLE_FONT. A test needs it to
// read a VM's screen.
func ConsoleFont(t *testing.T) *lab.Font {
	t.Helper()
	f, err := lab.ReadPSF(os.Getenv("CHALKLAB_CONSOLE_FONT"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// ScreenText returns the text on the VM's screen, with one line per row.
func ScreenText(vm *lab.VM, font *lab.Font) (string, error) {
	s, err := vm.Screen()
	if err != nil {
		return "", err
	}
	return strings.Join(font.Text(s), "\n"), nil
}

// WaitForScreen waits until the screen matches re and returns the last match. After the timeout it
// fails the test and logs the screen's text.
func WaitForScreen(t *testing.T, vm *lab.VM, font *lab.Font, re *regexp.Regexp, timeout time.Duration) []string {
	t.Helper()
	var text string
	var m []string
	err := Poll(timeout, 2*time.Second, func() error {
		var err error
		if text, err = ScreenText(vm, font); err != nil {
			return err
		}
		all := re.FindAllStringSubmatch(text, -1)
		if len(all) == 0 {
			return fmt.Errorf("the screen shows no %s", re)
		}
		m = all[len(all)-1]
		return nil
	})
	if err != nil {
		t.Fatalf("%v; the screen:\n%s", err, text)
	}
	return m
}

// RunChalklab runs CHALKLAB_CHALKLAB and logs its output. The limit is 30 minutes, because create
// installs the nodes.
func RunChalklab(t testing.TB, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return RunLogged(t, exec.CommandContext(ctx, os.Getenv("CHALKLAB_CHALKLAB"), args...))
}

// Node is a node of a lab, with its VM and the address of its chalkd as host:port.
type Node struct {
	VM   *lab.VM
	Addr string
}

// Lab is a lab created by StartLab. It has the nodes by name, chalklab's record of the lab, the
// output of chalklab create, and the lab's state directory with its cluster files, chalkos.yaml.
type Lab struct {
	Nodes map[string]*Node
	Lab   *lab.Lab
	Out   string
	State string
}

// StartLab creates a lab from labFile through chalklab and attaches to its VMs. name is the lab
// file's metadata.name. chalklab installs the nodes of each cluster with the secrets file from its
// Cluster document. args are further arguments for chalklab create.
//
// dir is for chalklab's state and the chalkctl contexts that it registers. chalkctl uses these
// contexts for the rest of the test. When the test ends, chalklab destroy removes the lab. If the
// test failed, the consoles are logged first.
func StartLab(t *testing.T, dir, name, labFile string, args ...string) *Lab {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	state, err := lab.StateDir(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Read the lab before destroy removes it, so that the consoles are also logged after a
		// failed create.
		l, _ := lab.ReadLab(state)
		if t.Failed() && l != nil {
			for _, n := range l.Nodes {
				LogConsoleTail(t, l.VMConfig(n).ConsolePath(), 200)
			}
		}
		if _, err := RunChalklab(t, "destroy"); err != nil {
			t.Errorf("chalklab destroy: %v", err)
		}
		if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("chalklab destroy left %s: %v", state, err)
		}
		if l != nil {
			for _, n := range l.Nodes {
				if lab.Running(l.VMConfig(n)) {
					t.Errorf("the VM of %s runs after chalklab destroy", n.Name)
				}
			}
		}
	})
	out, err := RunChalklab(t, append([]string{"create", "--lab", labFile}, args...)...)
	if err != nil {
		t.Fatalf("chalklab create: %v", err)
	}
	l, err := lab.ReadLab(state)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	nodes := map[string]*Node{}
	for _, n := range l.Nodes {
		vm, err := lab.AttachVM(ctx, l.VMConfig(n))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(vm.Detach)
		nodes[n.Name] = &Node{VM: vm, Addr: fmt.Sprintf("127.0.0.1:%d", n.ChalkdPort)}
	}
	return &Lab{Nodes: nodes, Lab: l, Out: out, State: state}
}
