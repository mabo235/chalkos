//go:build vmtest

package imagecheck

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/facts"
)

// nodeFacts serves the image's facts like chalkd: from its facts.json, with commands in the facts
// sandbox and the image's store. When the checker requests the fact probe, nodeFacts records in
// outsider whether another user of the node can access the check's socket, input or result.
type nodeFacts struct {
	l        *facts.Loader
	s        Sandbox
	outsider *error
}

func (f nodeFacts) Fact(name string, input map[string]any) (any, error) {
	if name == "probe" {
		*f.outsider = outsider(f.s)
	}
	return f.l.For(input).Fact(name)
}

// outsider runs TestOutsider as nobody while the unit runs. Before that, it checks as root that the
// files of the check exist and that only root can access the result.
func outsider(s Sandbox) error {
	for _, name := range []string{"facts.sock", "input", "result"} {
		if _, err := os.Stat(filepath.Join(s.Dir, name)); err != nil {
			return err
		}
	}
	if info, err := os.Stat(filepath.Join(s.Dir, "result")); err != nil || info.Mode().Perm() != 0o600 {
		return fmt.Errorf("the result's mode: %v, %v", info.Mode(), err)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "-test.v", "-test.run", "^TestOutsider$")
	cmd.Env = append(os.Environ(), "CHALKOS_IMAGECHECK_OUTSIDER="+s.Dir+":"+s.Public)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestOutsider") {
		return fmt.Errorf("another user reaches the check: %v\n%s", err, out)
	}
	return nil
}

// TestOutsider is run by outsider as another user. It tries to connect to the facts socket and to
// read the input and the result of a running check, and passes if all of this fails.
func TestOutsider(t *testing.T) {
	dir, public, ok := strings.Cut(os.Getenv("CHALKOS_IMAGECHECK_OUTSIDER"), ":")
	if !ok {
		t.Skip("outsider runs it")
	}
	for _, sock := range []string{filepath.Join(dir, "facts.sock"), filepath.Join(public, "facts.sock")} {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			t.Errorf("connected to %s", sock)
		}
	}
	for _, name := range []string{"input", "result"} {
		if _, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			t.Errorf("read %s", name)
		}
	}
}

// probeConfig returns a config for the image of CHALKOS_IMAGECHECK_SYSTEM with a Demo. The rule of
// the Demo reads the fact probe, which comes from a program of the image. The check of its output
// refuses the message "refuse".
func probeConfig(t *testing.T, message string) []string {
	t.Helper()
	docs, err := config.Parse(strings.NewReader(`
apiVersion: storage.chalkos.dev/v1alpha1
kind: SystemDisk
metadata: {name: system}
spec: {disk: {path: /dev/vda}}
---
apiVersion: demo.example.org/v1alpha1
kind: Demo
metadata: {name: one}
spec: {name: ` + message + `, token: {secretRef: {name: probe, key: token}}}
---
apiVersion: chalkos.dev/v1alpha1
kind: Secret
metadata: {name: probe}
spec: {data: {token: s3cret}}
`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Encode(config.Redact(docs))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSandboxOnANode runs the checker of the image with the store CHALKOS_IMAGECHECK_STORE in the
// sandbox, on a node with systemd. The image's chalkd, validator, renderer and fact program only
// exist in that store and not in the node's. The image-checker check runs this test. The build tag
// vmtest excludes it from other runs of go test.
func TestSandboxOnANode(t *testing.T) {
	store, system := os.Getenv("CHALKOS_IMAGECHECK_STORE"), os.Getenv("CHALKOS_IMAGECHECK_SYSTEM")
	if store == "" || system == "" {
		t.Fatal("CHALKOS_IMAGECHECK_STORE and CHALKOS_IMAGECHECK_SYSTEM name an image's store and system")
	}
	defs, err := facts.Read(filepath.Join(store, strings.TrimPrefix(system, "/nix/store/"), "etc/chalkos/facts.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The system's sw/bin/chalkd links to chalkd's package, which is in the store too.
	checker := filepath.Join(store, strings.TrimPrefix(system, "/nix/store/"), CheckerPath)
	if target, err := os.Readlink(checker); err == nil {
		checker = filepath.Join(store, strings.TrimPrefix(target, "/nix/store/"))
	}
	img := Image{Store: store, System: system, Checker: checker}
	s := DefaultSandbox("/run/chalkd/check")
	for _, tc := range []struct {
		message, refusal string
	}{
		{"hello", ""},
		{"veto", "the config is refused: Demo/one: spec.name: the name is vetoed"},
		{"refuse", "output demo: its check refused the rendered files (exit 1); see the node's journal"},
	} {
		var reached error = errors.New("the checker did not ask for the fact probe")
		f := nodeFacts{facts.NewLoader(context.Background(), defs, facts.Sandbox{Store: store}), s, &reached}
		res, err := s.Run(context.Background(), img, &checkv1.Input{Node: "n1", Platform: "metal", Delivered: probeConfig(t, tc.message)}, f)
		if err != nil {
			t.Fatalf("%s: %v", tc.message, err)
		}
		if res.GetError() != "" || res.GetRefusal().GetMessage() != tc.refusal {
			t.Errorf("%s: result %v, want the refusal %q", tc.message, res, tc.refusal)
		}
		if tc.refusal == "" && len(res.GetDocuments()) != 3 {
			t.Errorf("%s: documents %v", tc.message, res.GetDocuments())
		}
		if reached != nil {
			t.Errorf("%s: %v", tc.message, reached)
		}
	}
}
