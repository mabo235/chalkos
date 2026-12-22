package facts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/hook/runner"
)

// fakeRunner answers commands with the values in out, by program, and records their input.
type fakeRunner struct {
	out map[string]string
	// stderr is written to standard error by each program.
	stderr   string
	err      error
	block    bool
	argv     [][]string
	stdins   []map[string]any
	limits   []int
	commands []Command
}

func (f *fakeRunner) Run(ctx context.Context, c Command, stdin []byte, limit int, stderr io.Writer) ([]byte, error) {
	argv := c.Argv
	io.WriteString(stderr, f.stderr)
	f.argv = append(f.argv, argv)
	f.commands = append(f.commands, c)
	f.limits = append(f.limits, limit)
	var in map[string]any
	if err := json.Unmarshal(stdin, &in); err != nil {
		return nil, err
	}
	f.stdins = append(f.stdins, in)
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte(f.out[argv[0]]), f.err
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "facts.json")
	write(t, path, `{"share": {"file": "/state/demo/share.json"}, "disks": {"command": ["/nix/store/x/bin/chalkos-storage", "facts", "disks"], "inputs": ["fallbackSecret"]}}`)
	defs, err := Read(path)
	want := map[string]Definition{
		"share": {File: "/state/demo/share.json"},
		"disks": {Command: []string{"/nix/store/x/bin/chalkos-storage", "facts", "disks"}, Inputs: []string{FallbackSecret}},
	}
	if err != nil || !reflect.DeepEqual(defs, want) {
		t.Errorf("Read = %+v, %v", defs, err)
	}
	if defs, err := Read(filepath.Join(dir, "missing.json")); err != nil || len(defs) != 0 {
		t.Errorf("a missing file: %v, %v; want no facts", defs, err)
	}
	// Parse gives the same result for the content of a facts.json, as needed for an image that is
	// not running.
	if parsed, err := Parse(path, []byte(`{"share": {"file": "/state/demo/share.json"}, "disks": {"command": ["/nix/store/x/bin/chalkos-storage", "facts", "disks"], "inputs": ["fallbackSecret"]}}`)); err != nil || !reflect.DeepEqual(parsed, want) {
		t.Errorf("Parse = %+v, %v", parsed, err)
	}
	if _, err := Parse(path, []byte(`[]`)); err == nil {
		t.Error("Parse of no object: no error")
	}
	// Each definition is checked as it is read.
	write(t, path, `{"a": {"command": ["probe"]}, "b": {"file": "/x", "inputs": ["fallbackSecret"]}}`)
	if _, err := Read(path); err == nil || !strings.Contains(err.Error(), path+": fact a: ") || !strings.Contains(err.Error(), path+": fact b: ") {
		t.Errorf("Read of facts chalkd could not load: %v", err)
	}
}

// Check accepts a file with fields, and a program from the store with the fallback secret. It
// refuses all other forms.
func TestDefinitionCheck(t *testing.T) {
	const lock = "/nix/store/x/bin/lock"
	for name, tc := range map[string]struct {
		def  Definition
		want string
	}{
		"a file":                {Definition{File: "/state/x.json", Fields: []string{"kind"}, HashOthers: true}, ""},
		"a command":             {Definition{Command: []string{lock}, Inputs: []string{FallbackSecret}}, ""},
		"neither":               {Definition{}, "it has either a file or a command"},
		"both":                  {Definition{File: "/state/x.json", Command: []string{lock}}, "it has either a file or a command"},
		"a command with fields": {Definition{Command: []string{lock}, Fields: []string{"kind"}}, "only a file keeps fields or hashes them"},
		"a file with inputs":    {Definition{File: "/state/x.json", Inputs: []string{FallbackSecret}}, "only a command takes inputs"},
		"outside the store":     {Definition{Command: []string{"/usr/bin/lock"}}, `the command "/usr/bin/lock" is no program of the image's store`},
		"arguments with paths":  {Definition{Command: []string{lock, "--dir", "/var/lib/", "--at", "/run//x"}}, ""},
		"an unclean program":    {Definition{Command: []string{"/nix/store/x/../../usr/bin/lock", "--dir", "/var/lib/"}}, `the command "/nix/store/x/../../usr/bin/lock --dir /var/lib/" is no program of the image's store`},
		"an empty program":      {Definition{Command: []string{""}}, `the command "" is no program of the image's store`},
		"an unknown input":      {Definition{Command: []string{lock}, Inputs: []string{"token"}}, `there is no input "token"; the inputs are fallbackSecret`},
	} {
		err := tc.def.Check()
		if got := fmt.Sprint(err); (tc.want == "" && err != nil) || (tc.want != "" && got != tc.want) {
			t.Errorf("%s: Check = %v, want %q", name, err, tc.want)
		}
	}
}

// A file fact is the file's JSON, or null if the file is missing. During an install every fact is
// null, including command facts.
func TestFileFact(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "share.json"), `{"kind": "worker", "port": 6443}`)
	write(t, filepath.Join(dir, "broken.json"), `{"kind": s3cret}`)
	defs := map[string]Definition{
		"share":   {File: filepath.Join(dir, "share.json")},
		"missing": {File: filepath.Join(dir, "missing.json")},
		"broken":  {File: filepath.Join(dir, "broken.json")},
	}
	l := NewLoader(context.Background(), defs, nil)
	if v, err := l.Fact("share"); err != nil || !reflect.DeepEqual(v, map[string]any{"kind": "worker", "port": json.Number("6443")}) {
		t.Errorf("share = %v, %v", v, err)
	}
	if v, err := l.Fact("missing"); err != nil || v != nil {
		t.Errorf("missing = %v, %v; want null", v, err)
	}
	if _, err := l.Fact("broken"); err == nil || err.Error() != filepath.Join(dir, "broken.json")+" is not JSON" {
		t.Errorf("broken: err = %v", err)
	}
	r := &fakeRunner{out: map[string]string{"/bin/disks": `{"extra": {}}`}}
	defs["disks"] = Definition{Command: []string{"/bin/disks"}}
	install := NewLoader(context.Background(), defs, r)
	install.Install = true
	for _, name := range []string{"share", "broken", "disks"} {
		if v, err := install.Fact(name); err != nil || v != nil {
			t.Errorf("%s at an install = %v, %v; want null", name, v, err)
		}
	}
	if len(r.argv) != 0 {
		t.Errorf("an install ran %v", r.argv)
	}
}

// A file fact with fields only has those keys of the file's object.
func TestFileFactFields(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "share.json"), `{"kind": "worker", "caKey": "PRIVATE", "endpoint": "x"}`)
	write(t, filepath.Join(dir, "list.json"), `["PRIVATE"]`)
	l := NewLoader(context.Background(), map[string]Definition{
		"share": {File: filepath.Join(dir, "share.json"), Fields: []string{"kind", "type"}},
		"list":  {File: filepath.Join(dir, "list.json"), Fields: []string{"kind"}},
	}, nil)
	if v, err := l.Fact("share"); err != nil || !reflect.DeepEqual(v, map[string]any{"kind": "worker"}) {
		t.Errorf("share = %v, %v", v, err)
	}
	if _, err := l.Fact("list"); err == nil || strings.Contains(err.Error(), "PRIVATE") || !strings.Contains(err.Error(), "no JSON object") {
		t.Errorf("list: err = %v", err)
	}
}

// With HashOthers, a file fact has its fields and the SHA-256 of every other key's value. A string
// is hashed as it is, any other value as its JSON. Without fields, every key is hashed.
func TestFileFactHashOthers(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "share.json"), `{"kind": "worker", "caKey": "PRIVATE", "ca": {"key": "PRIVATE"}}`)
	l := NewLoader(context.Background(), map[string]Definition{
		"share":  {File: filepath.Join(dir, "share.json"), Fields: []string{"kind"}, HashOthers: true},
		"hashes": {File: filepath.Join(dir, "share.json"), HashOthers: true},
	}, nil)
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	want := map[string]any{"kind": "worker", "caKey": sum("PRIVATE"), "ca": sum(`{"key":"PRIVATE"}`)}
	if v, err := l.Fact("share"); err != nil || !reflect.DeepEqual(v, want) {
		t.Errorf("share = %v, %v; want %v", v, err, want)
	}
	want["kind"] = sum("worker")
	if v, err := l.Fact("hashes"); err != nil || !reflect.DeepEqual(v, want) {
		t.Errorf("hashes = %v, %v; want %v", v, err, want)
	}
}

// Loaders made with For share the delivery's facts. A file is read once, and a command runs once
// for each input. Overrides only apply to their own loader.
func TestLoaderFor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recorded.json")
	write(t, path, `{"volumes": {}}`)
	r := &fakeRunner{out: map[string]string{"/bin/disks": `{}`}}
	l := NewLoader(context.Background(), map[string]Definition{
		"recorded": {File: path},
		"share":    {File: filepath.Join(dir, "share.json")},
		"disks":    {Command: []string{"/bin/disks"}},
	}, r)
	l.Input = map[string]any{"config": map[string]any{"a": "b"}}
	l.Override("share", "overridden")
	for _, name := range []string{"recorded", "disks"} {
		if _, err := l.Fact(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	same := l.For(map[string]any{"config": map[string]any{"a": "b"}})
	other := l.For(map[string]any{"config": map[string]any{"a": "c"}})
	for _, f := range []*Loader{same, other} {
		if v, err := f.Fact("recorded"); err != nil || v == nil {
			t.Errorf("recorded = %v, %v; want the file read once", v, err)
		}
		if _, err := f.Fact("disks"); err != nil {
			t.Fatal(err)
		}
		if v, err := f.Fact("share"); err != nil || v != nil {
			t.Errorf("share = %v, %v; want the override left behind", v, err)
		}
	}
	if len(r.stdins) != 2 || r.stdins[1]["config"].(map[string]any)["a"] != "c" {
		t.Errorf("the command read %v, want once for each input", r.stdins)
	}
}

// A command reads the config and only the inputs it declares, and prints its fact as JSON. Each
// fact is loaded once per delivery. A fact that the image does not declare is null and runs
// nothing.
func TestCommandFact(t *testing.T) {
	r := &fakeRunner{out: map[string]string{"/bin/disks": `{"extra": {"present": true}}`, "/bin/fallback": `{"matches": true}`}}
	l := NewLoader(context.Background(), map[string]Definition{
		"disks":    {Command: []string{"/bin/disks", "facts", "disks"}},
		"fallback": {Command: []string{"/bin/fallback"}, Inputs: []string{FallbackSecret}},
	}, r)
	l.Input = map[string]any{"config": map[string]any{"a": "b"}, "oldConfig": map[string]any{}}
	l.Inputs = map[string]any{FallbackSecret: "s3cret"}
	for range 2 {
		if v, err := l.Fact("disks"); err != nil || !reflect.DeepEqual(v, map[string]any{"extra": map[string]any{"present": true}}) {
			t.Errorf("disks = %v, %v", v, err)
		}
	}
	if _, err := l.Fact("fallback"); err != nil {
		t.Fatal(err)
	}
	if v, err := l.Fact("undeclared"); err != nil || v != nil {
		t.Errorf("undeclared = %v, %v; want null", v, err)
	}
	if want := [][]string{{"/bin/disks", "facts", "disks"}, {"/bin/fallback"}}; !reflect.DeepEqual(r.argv, want) {
		t.Errorf("ran %v, want %v", r.argv, want)
	}
	if _, ok := r.stdins[0][FallbackSecret]; ok || !reflect.DeepEqual(r.stdins[0]["config"], map[string]any{"a": "b"}) {
		t.Errorf("disks read %v; want the config without the secret", r.stdins[0])
	}
	if r.stdins[1][FallbackSecret] != "s3cret" {
		t.Errorf("fallback read %v; want the secret it declares", r.stdins[1])
	}
	if !slices.Equal(r.limits, []int{command.MaxOutput, command.MaxOutput}) {
		t.Errorf("limits = %v", r.limits)
	}
	if want := []Command{{Name: "disks", Argv: []string{"/bin/disks", "facts", "disks"}}, {Name: "fallback", Argv: []string{"/bin/fallback"}, Secret: true}}; !reflect.DeepEqual(r.commands, want) {
		t.Errorf("ran %v, want %v", r.commands, want)
	}
}

// An override replaces a fact, and nothing is loaded.
func TestOverride(t *testing.T) {
	r := &fakeRunner{}
	l := NewLoader(context.Background(), map[string]Definition{"disks": {Command: []string{"/bin/disks"}}}, r)
	l.Override("disks", map[string]any{"x": true})
	if v, err := l.Fact("disks"); err != nil || !reflect.DeepEqual(v, map[string]any{"x": true}) || len(r.argv) != 0 {
		t.Errorf("disks = %v, %v; ran %v", v, err, r.argv)
	}
}

// The sandbox runs each command in its own transient unit, which cannot change the node. The unit
// has the properties of command.Hardened and runs as root, without capabilities or devices and with
// at most 256 MiB of memory. A fact that reads the fallback secret needs more for the passphrase
// test: CAP_SYS_ADMIN, the block devices, the device mapper and cryptsetup's lock directory.
func TestSandboxed(t *testing.T) {
	unit := "chalkos-fact-disks-0123456789ab.service"
	start := append([]string{"systemd-run", "--pipe", "--wait", "--quiet", "--collect", "--unit=" + unit}, command.Hardened...)
	own := []string{
		"--property=ReadOnlyPaths=-/state",
		"--property=PrivateTmp=yes",
		"--property=PrivateNetwork=yes",
		"--property=RestrictNamespaces=yes",
		"--property=RestrictAddressFamilies=AF_UNIX AF_ALG",
		"--property=DevicePolicy=closed",
	}
	disks := Command{Name: "disks", Argv: []string{"/nix/store/x/bin/chalkos-storage", "facts", "disks"}}
	want := slices.Concat(start, own, []string{
		"--property=CapabilityBoundingSet=",
		"--property=AmbientCapabilities=",
		"--property=MemoryMax=256M",
		"--property=RuntimeMaxSec=30000ms",
		"--", "/nix/store/x/bin/chalkos-storage", "facts", "disks",
	})
	if got, err := (Sandbox{}).command(unit, disks, Timeout); err != nil || !slices.Equal(got, want) {
		t.Errorf("command = %q, %v\nwant %q", got, err, want)
	}
	fallback := Command{Name: "fallback", Argv: []string{"/nix/store/x/bin/chalkos-storage", "facts", "fallback"}, Secret: true}
	wantFallback := slices.Concat(start, own, []string{
		"--property=CapabilityBoundingSet=CAP_SYS_ADMIN",
		"--property=AmbientCapabilities=",
		"--property=DeviceAllow=block-* rw",
		"--property=DeviceAllow=/dev/mapper/control rw",
		"--property=ReadWritePaths=-/run/cryptsetup",
		"--property=RuntimeMaxSec=5000ms",
		"--", "/nix/store/x/bin/chalkos-storage", "facts", "fallback",
	})
	if got, err := (Sandbox{}).command(unit, fallback, 5*time.Second); err != nil || !slices.Equal(got, wantFallback) {
		t.Errorf("command = %q, %v\nwant %q", got, err, wantFallback)
	}
	// No property may name a flavor's directory, because command.Hardened already hides all of
	// /run/chalkos.
	for _, arg := range slices.Concat(want, wantFallback) {
		if strings.Contains(arg, "/run/chalkos/") {
			t.Errorf("the sandbox names %s", arg)
		}
	}
	// For an image that is not running, its store is mounted over /nix/store. systemd-run looks for
	// the program on the node, so the command uses the store's path there. Links are followed
	// within that store, because a bin/ in nixpkgs often links into another package.
	store := filepath.Join(t.TempDir(), "nix", "store")
	for _, dir := range []string{"x/bin", "y/bin"} {
		if err := os.MkdirAll(filepath.Join(store, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(store, "y/bin/chalkos-storage"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"x/bin/chalkos-storage": "/nix/store/y/bin/chalkos-storage", "x/bin/out": "/etc/passwd"} {
		if err := os.Symlink(target, filepath.Join(store, link)); err != nil {
			t.Fatal(err)
		}
	}
	want = append(slices.Clone(want[:len(want)-4]), "--property=BindReadOnlyPaths="+store+":/nix/store",
		"--property=ExecPaths="+store, "--",
		store+"/y/bin/chalkos-storage", "facts", "disks")
	if got, err := (Sandbox{Store: store}).command(unit, disks, Timeout); err != nil || !slices.Equal(got, want) {
		t.Errorf("command = %v, %v\nwant %v", got, err, want)
	}
	// A link that leads out of the image's store fails. The node's own file does not belong to the
	// image.
	if _, err := (Sandbox{Store: store}).command(unit, Command{Name: "out", Argv: []string{"/nix/store/x/bin/out"}}, Timeout); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a link out of the store: err = %v", err)
	}
}

// Each run has its own unit, which runs at most until the run's deadline. If the run ends before
// its program, the unit is stopped and reset.
func TestSandboxStopsTheUnit(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	for name, body := range map[string]string{
		"systemd-run": `for a; do case $a in --unit=*|--property=RuntimeMaxSec=*) echo "$a" >>` + calls + ` ;; esac; done
exec sleep 30`,
		"systemctl": `echo "systemctl $*" >>` + calls,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := (Sandbox{}).Run(ctx, Command{Name: "disks", Argv: []string{"/nix/store/x/bin/disks"}}, nil, 100, io.Discard); err == nil {
		t.Fatal("a run past its deadline succeeded")
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	unit, ok := strings.CutPrefix(lines[0], "--unit=")
	if !ok || !regexp.MustCompile(`^chalkos-fact-disks-[0-9a-f]{12}\.service$`).MatchString(unit) {
		t.Fatalf("systemd-run got %q", lines)
	}
	if runFor, ok := strings.CutPrefix(lines[1], "--property=RuntimeMaxSec="); !ok || !strings.HasSuffix(runFor, "ms") || len(runFor) > 6 {
		t.Errorf("the unit runs for %q, want at most the run's second", runFor)
	}
	if want := []string{"systemctl stop " + unit, "systemctl reset-failed " + unit}; !slices.Equal(lines[2:], want) {
		t.Errorf("systemctl ran %q, want %q", lines[2:], want)
	}
}

// A command must be a clean path in the image's store. A sandbox joins the path to the store's
// place on the node, and a .. could lead out of it.
func TestCommandInStore(t *testing.T) {
	for cmd, ok := range map[string]bool{
		"/nix/store/x/bin/disks":           true,
		"/nix/store/x/../../../etc/passwd": false,
		"/nix/store/../store/x/bin/disks":  false,
		"/nix/store/x//bin/disks":          false,
		"/nix/store/":                      false,
		"/usr/bin/disks":                   false,
	} {
		if err := (Definition{Command: []string{cmd}}).Check(); (err == nil) != ok {
			t.Errorf("%s: err = %v", cmd, err)
		}
	}
}

// If a command fails or does not print JSON, the error shows none of its output, which could
// contain the config. The output goes to the journal.
func TestCommandFailures(t *testing.T) {
	defs := map[string]Definition{"disks": {Command: []string{"/bin/disks"}}}
	for name, tc := range map[string]struct {
		r         *fakeRunner
		want, log string
	}{
		"exit status": {&fakeRunner{err: &command.Error{Status: "exit 1"}, stderr: "no disk for s3cret\n"},
			"the command failed (exit 1); see the node's journal", "fact disks: /bin/disks failed (exit 1); journalctl CHALKOS_FACT=disks shows what it wrote to standard error"},
		"not JSON": {&fakeRunner{out: map[string]string{"/bin/disks": "s3cret: ok"}},
			"/bin/disks printed no JSON; see the node's journal", "fact disks: /bin/disks printed no JSON: invalid character"},
		"two values": {&fakeRunner{out: map[string]string{"/bin/disks": "{} {}"}},
			"/bin/disks printed no JSON; see the node's journal", "data after the JSON value"},
		"too long": {&fakeRunner{out: map[string]string{"/bin/disks": `"` + strings.Repeat("x", command.MaxOutput) + `"`}},
			"/bin/disks printed more than 1048576 bytes", ""},
		"timeout": {&fakeRunner{block: true}, "/bin/disks did not finish within 50ms", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			l := NewLoader(context.Background(), defs, tc.r)
			l.Journal = func(map[string]string) func(runner.Line) { return func(runner.Line) {} }
			l.Timeout = 50 * time.Millisecond
			if _, err := l.Fact("disks"); err == nil || err.Error() != tc.want {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if !strings.Contains(logged.String(), tc.log) {
				t.Errorf("logged %q, want %q", logged.String(), tc.log)
			}
		})
	}
}

// If a command that reads an input such as the fallback secret fails, only the length of its
// standard error is logged, because clients with the reader role can read the journal.
func TestCommandWithInputsFails(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	echo := `{"config":{"a":"b"},"fallbackSecret":"s3cret"}`
	r := &fakeRunner{err: &command.Error{Status: "exit 1"}, stderr: "cannot read " + echo}
	l := NewLoader(context.Background(), map[string]Definition{"fallback": {Command: []string{"/bin/fallback"}, Inputs: []string{FallbackSecret}}}, r)
	l.Inputs = map[string]any{FallbackSecret: "s3cret"}
	l.Journal = func(map[string]string) func(runner.Line) {
		return func(line runner.Line) { t.Errorf("the journal got %q", line.Message) }
	}
	if _, err := l.Fact("fallback"); err == nil || err.Error() != "the command failed (exit 1); see the node's journal" {
		t.Errorf("err = %v", err)
	}
	want := "fact fallback: /bin/fallback failed (exit 1) and wrote 58 bytes to standard error, which chalkd does not log, since the program reads fallbackSecret"
	if !strings.Contains(logged.String(), want) || strings.Contains(logged.String(), "s3cret") {
		t.Errorf("logged %q, want %q", logged.String(), want)
	}
}

// Every line that a command writes to standard error goes to the journal with the fact's name, even
// if there are many and the command succeeds.
func TestCommandFactLogsEveryLine(t *testing.T) {
	var b strings.Builder
	for i := range 500 {
		fmt.Fprintf(&b, "line %d of what the command says\n", i)
	}
	want := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	r := &fakeRunner{out: map[string]string{"/bin/disks": "{}"}, stderr: b.String()}
	l := NewLoader(context.Background(), map[string]Definition{"disks": {Command: []string{"/bin/disks"}}}, r)
	var got []string
	l.Journal = func(fields map[string]string) func(runner.Line) {
		if fields["CHALKOS_FACT"] != "disks" {
			t.Errorf("fields %v", fields)
		}
		return func(line runner.Line) { got = append(got, line.Message) }
	}
	if _, err := l.Fact("disks"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the journal got %d lines, want %d", len(got), len(want))
	}
}

// If a command that reads an input succeeds, only the length of its standard error is logged.
func TestCommandFactWithInputsLogsNothing(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	r := &fakeRunner{out: map[string]string{"/bin/fallback": "true"}, stderr: "tested s3cret\n"}
	l := NewLoader(context.Background(), map[string]Definition{"fallback": {Command: []string{"/bin/fallback"}, Inputs: []string{FallbackSecret}}}, r)
	l.Inputs = map[string]any{FallbackSecret: "s3cret"}
	l.Journal = func(map[string]string) func(runner.Line) {
		return func(line runner.Line) { t.Errorf("the journal got %q", line.Message) }
	}
	if _, err := l.Fact("fallback"); err != nil {
		t.Fatal(err)
	}
	want := "fact fallback: /bin/fallback wrote 14 bytes to standard error, which chalkd does not log, since the program reads fallbackSecret"
	if !strings.Contains(logged.String(), want) || strings.Contains(logged.String(), "s3cret") {
		t.Errorf("logged %q, want %q", logged.String(), want)
	}
}
