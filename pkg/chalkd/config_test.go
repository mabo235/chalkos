package chalkd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/reason"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/testwait"
	"github.com/chalkos-dev/chalkos/pkg/tool"
	"github.com/chalkos-dev/chalkos/pkg/tool/tooltest"
)

// baseConfig is the config of a node with the test server's image. Its Demo has a secret token.
const baseConfig = `
apiVersion: storage.chalkos.dev/v1alpha1
kind: SystemDisk
metadata: {name: system}
spec: {disk: {path: /dev/vda}}
---
apiVersion: demo.example.org/v1alpha1
kind: Demo
metadata: {name: one}
spec: {name: first, token: {secretRef: {name: demo, key: token}}}
---
apiVersion: chalkos.dev/v1alpha1
kind: Secret
metadata: {name: demo}
spec: {data: {token: s3cret}}
`

// hostConfig returns a Host document with the given name and hostname.
func hostConfig(name, hostname string) string {
	return "---\napiVersion: chalkos.dev/v1alpha1\nkind: Host\nmetadata: {name: " + name + "}\nspec: {hostname: " + hostname + "}\n"
}

const timeSyncConfig = `---
apiVersion: time.chalkos.dev/v1alpha1
kind: TimeSync
metadata: {name: time}
spec: {servers: [{host: ntp.lan}]}
`

// schemaFixtures are the schemas of the built-in kinds, a networkd Network and the Demo extension
// kind, whose token is a secretRef.
var schemaFixtures = []string{
	schematest.Builtin,
	schematest.Networkd,
	schematest.Image,
}

// fixtureSchemas returns the fixture schemas by file name, as an install header carries them.
func fixtureSchemas(t *testing.T) map[string][]byte {
	t.Helper()
	return schematest.Files(t, schemaFixtures...)
}

// writeSchemas writes the fixture schemas into the test server's contract and loads it again.
func writeSchemas(t *testing.T, s *Server) {
	t.Helper()
	for name, b := range fixtureSchemas(t) {
		write(t, filepath.Join(contractFile(s, contract.SchemasDir), name), string(b))
	}
	reloadContract(t, s)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func hashOf(t *testing.T, text string) string {
	t.Helper()
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	h, err := config.Hash(docs)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// configServer returns a normal-mode server of node n1 that runs baseConfig. STATE has the config
// set, its identity and that identity's pinned storage section. The image has the built-in effects.
// demo.service is granted the Demo kind and restarts when the output demo, the Demo documents,
// changes.
func configServer(t *testing.T) (*Server, *tooltest.Runner) {
	t.Helper()
	s, r := newTestServer(t, normal, vda, vdb)
	withNodeCertificate(t, s)
	writeSchemas(t, s)
	writeServices(t, s, `{"demo": {"kinds": ["Demo"]}}`)
	writeOutputs(t, s, map[string]outputs.Definition{
		"demo":     demoOutput(t, s, `cat > "$OUT/demo.json"`, ""),
		"networkd": networkdOutput(t, s),
		"chrony":   chronyOutput(t, s),
	})
	writeEffects(t, s, `{"demo": {"outputs": ["demo"], "restart": ["demo.service"]}}`)
	schemas := s.Loader.Contract.Schemas
	c, err := configure("n1", baseConfig, schemas, config.Target{Platform: "metal"})
	if err != nil {
		t.Fatal(err)
	}
	var id identity.Identity
	if err := json.Unmarshal(c.Identity, &id); err != nil {
		t.Fatal(err)
	}
	section, err := json.Marshal(id.Storage)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Paths.StateDir, "storage")
	write(t, filepath.Join(dir, "storage.json"), string(section))
	writePins(t, s, systemPin(map[string]string{"var": varUUID}))
	if err := slot.Write(slotOf(t, s), c); err != nil {
		t.Fatal(err)
	}
	// As at boot, the outputs are in place, including those of networkd and chrony.
	if err := s.Loader.Load(); err != nil {
		t.Fatal(err)
	}
	return s, r
}

func sendConfig(s *Server, text string) (*nodev1.ApplyConfigResponse, error) {
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Config: text})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func TestApplyConfig(t *testing.T) {
	s, r := configServer(t)
	next := strings.NewReplacer("token: s3cret", "token: n3w", "name: first", "name: second").Replace(baseConfig)

	resp, err := sendConfig(s, next)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"systemctl show --property=ActiveState --value demo.service", "systemctl try-restart demo.service"}; !slices.Equal(r.Calls, want) {
		t.Errorf("commands = %v, want %v", r.Calls, want)
	}
	if !slices.Equal(resp.RestartedUnits, []string{"demo.service"}) || len(resp.Changes) != 0 {
		t.Errorf("response = %+v", resp)
	}
	if v, err := slot.Version(slotOf(t, s)); err != nil || v != hashOf(t, next) {
		t.Errorf("stored version = %q, %v; want the hash of the delivered documents", v, err)
	}
	stored := readFile(t, filepath.Join(slotOf(t, s), "documents", "demo.example.org", "Demo", "one.json"))
	if !strings.Contains(stored, `"name":"second"`) || !strings.Contains(stored, `"replicas":1`) {
		t.Errorf("stored Demo = %s, want the new name and the schema's default replicas", stored)
	}
	if info, err := os.Stat(filepath.Join(slotOf(t, s), "documents", "secrets", "demo.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("stored Secret: %v, %v", info, err)
	}
	var id identity.Identity
	if err := json.Unmarshal([]byte(identityOf(t, s)), &id); err != nil ||
		id.Hostname != "n1" || id.Platform != "metal" {
		t.Errorf("identity on STATE = %+v, %v", id, err)
	}
	if got := readFile(t, filepath.Join(s.Loader.RunDir, "credentials", "demo", "demo.token")); got != "n3w" {
		t.Errorf("demo's credential = %q", got)
	}
	if got := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json")); !strings.Contains(got, `"name":"second"`) || !strings.Contains(got, `"node":{"name":"n1"}`) || strings.Contains(got, "n3w") {
		t.Errorf("the output demo = %s, want the new Demo for n1 without the secret", got)
	}
	runConfig, err := filepath.EvalSymlinks(filepath.Join(s.Loader.RunDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	err = filepath.WalkDir(runConfig, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		files = append(files, strings.TrimPrefix(path, runConfig+"/"))
		if text := readFile(t, path); strings.Contains(text, "n3w") || strings.Contains(text, "s3cret") {
			t.Errorf("%s holds a secret value: %s", path, text)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(files, "demo.example.org/Demo/one.json") || slices.ContainsFunc(files, func(f string) bool { return strings.Contains(f, "Secret") }) {
		t.Errorf("/run/chalkos/config holds %v", files)
	}
}

// An effect on a kind fires when a document of that kind changes, or a Secret such a document
// references. It does not fire when another kind changes.
func TestApplyConfigTakesEffectsOnKinds(t *testing.T) {
	for name, tc := range map[string]struct {
		next string
		want bool
	}{
		"a changed Demo":   {strings.Replace(baseConfig, "name: first", "name: second", 1), true},
		"a rotated Secret": {strings.Replace(baseConfig, "token: s3cret", "token: n3w", 1), true},
		"another kind":     {baseConfig + timeSyncConfig, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			writeEffects(t, s, `{"demo-kind": {"kinds": ["Demo"], "restart": ["kind.service"]}}`)
			resp, err := sendConfig(s, tc.next)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(resp.RestartedUnits, "kind.service"); got != tc.want {
				t.Errorf("restarted %v; want kind.service among them: %v", resp.RestartedUnits, tc.want)
			}
		})
	}
}

// TestApplyConfigRetriesEffectsOnKinds renames a Demo in a delivery that fails part way, so the
// kind's effect stays due. A retry of the same config still restarts the effect's unit. Once the
// config is applied completely, delivering it again changes nothing.
func TestApplyConfigRetriesEffectsOnKinds(t *testing.T) {
	s, r := configServer(t)
	writeEffects(t, s, `{"demo-kind": {"kinds": ["Demo"], "restart": ["kind.service"]}}`)
	renamed := strings.Replace(baseConfig, "name: first", "name: second", 1)
	r.Rules = []tooltest.Rule{{Prefix: "systemctl try-restart", Err: errors.New("exit status 1")}}
	if _, err := sendConfig(s, renamed); err == nil || !strings.Contains(err.Error(), "kind.service") {
		t.Fatalf("err = %v, want kind.service named among the units to restart by hand", err)
	}
	r.Rules, r.Calls = nil, nil
	resp, err := sendConfig(s, renamed)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(resp.RestartedUnits, "kind.service") {
		t.Errorf("the retry restarted %v, want kind.service among them", resp.RestartedUnits)
	}
	if _, err := os.Stat(s.Paths.EffectsBaseline); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("baseline after a delivery applied whole: %v", err)
	}
	r.Calls = nil
	resp, err = sendConfig(s, renamed)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(resp.RestartedUnits, "kind.service") {
		t.Errorf("the same config again restarted %v", resp.RestartedUnits)
	}
}

// lateHookEffects restart demo.service when the demo output changes, and then run hook. If hook
// fails, the delivery fails after it has restarted demo.service.
const lateHookEffects = `{"demo": {"outputs": ["demo"], "restart": ["demo.service"]}, "late": {"outputs": ["demo"], "run": ["hook"]}}`

// TestApplyConfigUndoesAFailedDelivery fails a delivery after it restarted demo.service, which then
// runs the failed delivery's config. Delivering the previous config must restart demo.service
// again. The same must happen after a delivery that rendered its outputs but failed before it wrote
// the slot.
func TestApplyConfigUndoesAFailedDelivery(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, lateHookEffects)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "run hook") {
		t.Fatalf("err = %v, want the hook's failure", err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Fatalf("the failed delivery ran %v, want demo.service restarted", r.Calls)
	}
	r.ResetCalls()
	if _, err := sendConfig(s, baseConfig); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the config from before ran %v, want demo.service restarted", r.Calls)
	}
	if exists(s.Paths.EffectsBaseline) {
		t.Error("the baseline stays after a delivery applied whole")
	}
	r.ResetCalls()
	if _, err := sendConfig(s, baseConfig); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the same config again ran %v", r.Calls)
	}
}

// TestApplyConfigUndoesADeliveryThatStoppedPartWay stops a delivery while it restarts demo.service,
// as a crash or panic would. No error is recorded, but the baseline has the attempt from before its
// first change. Delivering the previous config must restart demo.service again.
func TestApplyConfigUndoesADeliveryThatStoppedPartWay(t *testing.T) {
	s, r := configServer(t)
	stopped := false
	r.Before = func(line string) {
		if line == "systemctl try-restart demo.service" && !stopped {
			stopped = true
			panic("stopped")
		}
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = sendConfig(s, nextConfig)
	}()
	if !stopped {
		t.Fatalf("the delivery ran %v, want demo.service restarted", r.Calls)
	}
	r.ResetCalls()
	if _, err := sendConfig(s, baseConfig); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("the config from before ran %v, want demo.service restarted", r.Calls)
	}
}

// TestApplyConfigUndoesAFailedDeliveryOnItsFacts fails a delivery that changed the host name and
// restarted namer.service, whose rule reads only that fact. namer.service then runs with the new
// name. Delivering the previous config must compare the facts too, and restart namer.service again.
func TestApplyConfigUndoesAFailedDeliveryOnItsFacts(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.FactsFile, `{"node": {"file": "`+filepath.Join(s.Loader.RunDir, "node.json")+`", "fields": ["hostname"]}}`)
	writeContract(t, s, contract.EffectsFile, `{"namer": {"when": "facts.node != oldFacts.node", "restart": ["namer.service"]},
	  "late": {"when": "facts.node != oldFacts.node", "run": ["hook"]}}`)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	if _, err := sendConfig(s, baseConfig+hostConfig("default", "h2")); err == nil || !strings.Contains(err.Error(), "run hook") {
		t.Fatalf("err = %v, want the hook's failure", err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart namer.service") {
		t.Fatalf("the failed delivery ran %v, want namer.service restarted", r.Calls)
	}
	for _, step := range []struct {
		name     string
		restarts bool
	}{{"the config from before", true}, {"the same config again", false}} {
		r.ResetCalls()
		resp, err := sendConfig(s, baseConfig)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(r.Calls, "systemctl try-restart namer.service"); got != step.restarts {
			t.Errorf("%s: restarted %v, want %v: %v", step.name, got, step.restarts, r.Calls)
		}
		if len(resp.Warnings) > 0 {
			t.Errorf("%s: warnings %q", step.name, resp.Warnings)
		}
	}
}

// factSequence answers each command fact with the next of its values, and repeats the last one.
type factSequence struct{ values []string }

func (f *factSequence) Run(context.Context, facts.Command, []byte, int, io.Writer) ([]byte, error) {
	v := f.values[0]
	if len(f.values) > 1 {
		f.values = f.values[1:]
	}
	return []byte(v), nil
}

// TestApplyConfigUndoesAFailedDeliveryOfTheSameConfig fails a delivery that keeps the config and
// changes only a fact, as a share does. namer.service was restarted and runs with the changed fact.
// The next delivery finds the original fact again and must restart namer.service.
func TestApplyConfigUndoesAFailedDeliveryOfTheSameConfig(t *testing.T) {
	s, r := configServer(t)
	lock := &factSequence{values: []string{`"a"`, `"b"`}}
	s.Facts = lock
	writeContract(t, s, contract.FactsFile, `{"lock": {"command": ["/nix/store/x-lock/bin/lock"]}}`)
	writeContract(t, s, contract.EffectsFile, `{"namer": {"when": "facts.lock != oldFacts.lock", "restart": ["namer.service"]},
	  "late": {"when": "facts.lock != oldFacts.lock", "run": ["hook"]}}`)
	r.Rules = append([]tooltest.Rule{{Prefix: "hook", Err: errors.New("exit status 1"), Times: 1}}, r.Rules...)
	if _, err := sendConfig(s, baseConfig); err == nil || !strings.Contains(err.Error(), "run hook") {
		t.Fatalf("err = %v, want the hook's failure", err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart namer.service") {
		t.Fatalf("the failed delivery ran %v, want namer.service restarted", r.Calls)
	}
	lock.values = []string{`"a"`}
	r.ResetCalls()
	if _, err := sendConfig(s, baseConfig); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart namer.service") {
		t.Errorf("the fact as it was ran %v, want namer.service restarted", r.Calls)
	}
}

// TestApplyConfigTakesTheEffectsOfADeliveryFailedBeforeItsSlot fails a delivery before it writes
// the slot, so it takes no effect. The baseline keeps the effect due, and the next delivery takes
// it, even though it delivers the previous config.
func TestApplyConfigTakesTheEffectsOfADeliveryFailedBeforeItsSlot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, `{"named": {"when": "config[\"demo.example.org/v1alpha1\"].Demo.one.spec.name != oldConfig[\"demo.example.org/v1alpha1\"].Demo.one.spec.name", "run": ["reload-demo"]}}`)
	slots := filepath.Dir(slotOf(t, s))
	// No new slot can be created in a read-only directory.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	r.ResetCalls()
	if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "store the config") {
		t.Fatalf("err = %v, want the slot's failure", err)
	}
	if slices.Contains(r.Calls, "reload-demo") {
		t.Fatalf("the failed delivery took its effect: %v", r.Calls)
	}
	if err := os.Chmod(slots, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfig(s, baseConfig); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "reload-demo") {
		t.Errorf("the config from before did not take the effect: %v", r.Calls)
	}
}

// TestApplyConfigComparesKindsWithTheBaselineOnAKeptDelivery covers a delivery without config,
// which checks no document against schemas. It must still hash the kinds with the running image's
// schemas, both now and in the baseline of a failed delivery. Otherwise a referenced Secret would
// make a kind look changed and wrongly fire its effect.
func TestApplyConfigComparesKindsWithTheBaselineOnAKeptDelivery(t *testing.T) {
	s, r := configServer(t)
	writeEffects(t, s, `{"demo-kind": {"kinds": ["Demo"], "restart": ["kind.service"]}}`)
	next := baseConfig + networkConfig
	r.Rules = []tooltest.Rule{{Prefix: "systemctl reload systemd-networkd.service", Err: errors.New("exit status 1")}}
	if _, err := sendConfig(s, next); err == nil {
		t.Fatal("the failed reload went unreported")
	}
	if _, err := os.Stat(s.Paths.EffectsBaseline); err != nil {
		t.Fatalf("baseline: %v, want one left by the failed reload", err)
	}
	r.Rules, r.Calls = nil, nil
	resp, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, s.Certificate.ClusterCA())})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(resp.RestartedUnits, "kind.service") {
		t.Errorf("restarted %v, want kind.service left alone: Demo's kind did not change", resp.RestartedUnits)
	}
}

// TestApplyConfigTakesTheNodesNameFromItsCertificate checks that the config is translated for the
// node in the node certificate, as the documents do not name one. A refusal mentions that name. A
// node without a certificate translates no config.
func TestApplyConfigTakesTheNodesNameFromItsCertificate(t *testing.T) {
	s, _ := configServer(t)
	doc := baseConfig
	if _, err := sendConfig(s, doc); err != nil {
		t.Fatal(err)
	}
	var id identity.Identity
	if err := json.Unmarshal([]byte(identityOf(t, s)), &id); err != nil {
		t.Fatal(err)
	}
	if id.Hostname != "n1" {
		t.Errorf("hostname = %q, want n1, the node certificate's name", id.Hostname)
	}
	_, err := sendConfig(s, strings.Replace(doc, "{disk: {path: /dev/vda}}", "{disk: {path: /dev/vda}, var: {size: 1G}}", 1))
	if err == nil || !strings.Contains(err.Error(), "the config takes a reinstall of n1: ") || !strings.Contains(err.Error(), "only a reinstall of n1 carries it out") {
		t.Errorf("err = %v, want a refusal naming n1", err)
	}
	s.Certificate = nil
	if _, err := sendConfig(s, doc); codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "node certificate") {
		t.Errorf("err = %v, want an internal error for the missing node certificate", err)
	}
}

func TestApplyConfigRefusesAnInvalidSet(t *testing.T) {
	s, r := configServer(t)
	_, err := sendConfig(s, strings.Replace(baseConfig, "{disk: {path: /dev/vda}}", "{disk: {path: vda}}", 1))
	if codeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), `SystemDisk "system"`) {
		t.Fatalf("err = %v, want a refusal naming the SystemDisk", err)
	}
	if len(r.Calls) != 0 {
		t.Errorf("ran %v for a refused config", r.Calls)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
		t.Error("stored a refused config")
	}
}

// TestApplyConfigFailingRestartNamesTheUnits checks that the error lists every unit of the failed
// systemctl call, because systemctl does not say which of them failed. An operator can then restart
// them without delivering the config again. A failed call does not stop the others.
func TestApplyConfigFailingRestartNamesTheUnits(t *testing.T) {
	s, r := configServer(t)
	r.Rules = append(r.Rules,
		tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value chalkos-chrony-dhcp.service", Out: "failed\n"},
		tooltest.Rule{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")})
	next := strings.Replace(baseConfig, "name: first", "name: second", 1) + timeSyncConfig
	_, err := sendConfig(s, next)
	if err == nil || !strings.Contains(err.Error(), "try-restart demo.service: exit status 1; the delivery is applied, so restart demo.service by hand") || strings.Contains(err.Error(), "chalkos-chrony-dhcp.service by hand") {
		t.Fatalf("err = %v, want it to name demo.service alone", err)
	}
	if !slices.Contains(r.Calls, "systemctl restart chalkos-chrony-dhcp.service") {
		t.Errorf("commands = %v; a failed restart must not stop the others", r.Calls)
	}
}

// TestApplyConfigReloadsThenRestarts checks the order of the due effects after a delivery. chalkd
// reloads the running units in one call, runs the commands, and then restarts units. A unit it
// restarts is not reloaded. Units that must also start get restart, after reset-failed if they had
// failed. The others get try-restart. Each verb is one call, and the response lists the restarted
// units. An effect fires on a changed output or on its rule.
func TestApplyConfigReloadsThenRestarts(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, `{
	  "demo": {"outputs": ["demo"], "restart": ["demo.service"]},
	  "demo-reload": {"outputs": ["demo"], "reload": ["demo.service"], "run": ["democtl", "reload"]},
	  "logger": {"outputs": ["demo"], "reload": ["logger.service"]},
	  "stopped": {"when": "true", "reload": ["stopped.service"]},
	  "watcher": {"when": "config[\"demo.example.org/v1alpha1\"].Demo.one.spec.name != oldConfig[\"demo.example.org/v1alpha1\"].Demo.one.spec.name", "restart": ["watcher.service"]},
	  "starter": {"outputs": ["demo"], "restart": ["starter.service"], "start": true},
	  "broken": {"outputs": ["demo"], "restart": ["broken.service"]},
	  "idle": {"when": "false", "restart": ["idle.service"]}
	}`)
	r.Rules = append(r.Rules,
		tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value stopped.service", Out: "inactive\n"},
		tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value broken.service", Out: "failed\n"})
	resp, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	if err != nil {
		t.Fatal(err)
	}
	got := r.Calls
	want := []string{
		"systemctl show --property=ActiveState --value demo.service",
		"systemctl show --property=ActiveState --value logger.service",
		"systemctl show --property=ActiveState --value stopped.service",
		"systemctl show --property=ActiveState --value broken.service",
		"systemctl show --property=ActiveState --value starter.service",
		"systemctl show --property=ActiveState --value watcher.service",
		"systemctl show --property=Names,After logger.service broken.service starter.service demo.service watcher.service",
		"systemctl reload logger.service",
		"democtl reload",
		"systemctl reset-failed broken.service",
		"systemctl restart broken.service starter.service",
		"systemctl try-restart demo.service watcher.service",
	}
	if !slices.Equal(got, want) {
		t.Errorf("commands:\n got: %s\nwant: %s", strings.Join(got, "\n      "), strings.Join(want, "\n      "))
	}
	if !slices.Equal(resp.RestartedUnits, []string{"broken.service", "demo.service", "starter.service", "watcher.service"}) {
		t.Errorf("restarted %v", resp.RestartedUnits)
	}
}

// TestApplyConfigActsInUnitOrder checks the order of the units in each systemctl call. systemctl
// queues their jobs one by one, and the first job starts at once, so a unit must come after those
// it is ordered after. After uses a unit's main name, and a unit given by an alias is matched
// through its Names.
//
// Units without an order between them keep their place. The units of a cycle keep their order too,
// but come last. The given order is kept when systemctl does not answer, shows too few units, or
// shows units that were not asked for.
func TestApplyConfigActsInUnitOrder(t *testing.T) {
	const effects = `{
	  "reload": {"outputs": ["demo"], "reload": ["a.service", "b.service", "c.service", "d.service"]},
	  "restart": {"outputs": ["demo"], "restart": ["x.service", "y.service"]}
	}`
	const show = "systemctl show --property=Names,After a.service b.service c.service d.service x.service y.service"
	for _, tc := range []struct {
		name, out     string
		err           error
		reload, retry string
	}{
		{
			// a.service follows c.service, whose main name is real-c.service, and units outside the
			// delivery. c.service follows d.service, because of d.service's Before=. y.service
			// follows x.service.
			name:   "order",
			out:    "Names=a.service\nAfter=real-c.service sysinit.target\n\nNames=b.service\nAfter=\n\nAfter=d.service\nNames=real-c.service c.service\n\nNames=d.service\nAfter=basic.target\n\nNames=x.service\nAfter=\n\nNames=y.service\nAfter=x.service\n",
			reload: "b.service d.service c.service a.service",
			retry:  "x.service y.service",
		},
		{
			// a.service and b.service follow each other, so they come last in the given order.
			// d.service follows c.service.
			name:   "cycle",
			out:    "Names=a.service\nAfter=b.service\n\nNames=b.service\nAfter=a.service\n\nNames=c.service\nAfter=\n\nNames=d.service\nAfter=c.service\n\nNames=x.service\nAfter=y.service\n\nNames=y.service\nAfter=\n",
			reload: "c.service d.service a.service b.service",
			retry:  "y.service x.service",
		},
		{
			name:   "no answer",
			err:    errors.New("exit status 1"),
			reload: "a.service b.service c.service d.service",
			retry:  "x.service y.service",
		},
		{
			// For a glob, systemctl shows the matching units and not the glob.
			name:   "other units",
			out:    "Names=a@1.service\nAfter=d.service\n\nNames=b.service\nAfter=\n\nNames=c.service\nAfter=\n\nNames=d.service\nAfter=\n\nNames=x.service\nAfter=y.service\n\nNames=y.service\nAfter=\n",
			reload: "a.service b.service c.service d.service",
			retry:  "x.service y.service",
		},
		{
			name:   "too few units",
			out:    "Names=a.service\nAfter=d.service\n",
			reload: "a.service b.service c.service d.service",
			retry:  "x.service y.service",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := configServer(t)
			writeContract(t, s, contract.EffectsFile, effects)
			r.Rules = append(r.Rules, tooltest.Rule{Prefix: show, Out: tc.out, Err: tc.err})
			if _, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1)); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{show, "systemctl reload " + tc.reload, "systemctl try-restart " + tc.retry} {
				if !slices.Contains(r.Calls, want) {
					t.Errorf("commands = %q, want %q", r.Calls, want)
				}
			}
		})
	}
}

// TestApplyConfigRestartsFailedInUnitOrder checks that a failed unit of a reload is restarted after
// the reloads, in order with the other units that start.
func TestApplyConfigRestartsFailedInUnitOrder(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, `{
	  "a": {"outputs": ["demo"], "reload": ["vrf.service", "resolvers.service"]},
	  "b": {"outputs": ["demo"], "restart": ["late.service"], "start": true}
	}`)
	r.Rules = append(r.Rules,
		tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value vrf.service", Out: "failed\n"},
		tooltest.Rule{Prefix: "systemctl show --property=Names,After resolvers.service vrf.service late.service", Out: "Names=resolvers.service\nAfter=vrf.service\n\nNames=vrf.service\nAfter=late.service\n\nNames=late.service\nAfter=\n"})
	if _, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1)); err != nil {
		t.Fatal(err)
	}
	reload := slices.Index(r.Calls, "systemctl reload resolvers.service")
	restart := slices.Index(r.Calls, "systemctl restart late.service vrf.service")
	if reload < 0 || restart < reload {
		t.Errorf("commands = %q, want the reload of resolvers.service, then the restart of late.service and vrf.service", r.Calls)
	}
}

// networkConfig is a networkd Network document. The networkd output renders it as a unit.
const networkConfig = `---
apiVersion: networkd.chalkos.dev/v1alpha1
kind: Network
metadata: {name: 10-uplink}
spec: {match: {name: enp1s0}, network: {address: [10.0.0.11/24]}}
`

// TestApplyConfigReloadsNetworkd checks that networkd reloads its units only when the networkd
// documents change.
func TestApplyConfigReloadsNetworkd(t *testing.T) {
	s, r := configServer(t)
	for _, step := range []struct {
		name, config string
		reloads      bool
	}{
		{"unchanged", baseConfig, false},
		{"a Network added", baseConfig + networkConfig, true},
		{"the same Network", baseConfig + networkConfig, false},
		{"another Demo", strings.Replace(baseConfig, "name: first", "name: second", 1) + networkConfig, false},
		{"another address", baseConfig + strings.Replace(networkConfig, "10.0.0.11", "10.0.0.12", 1), true},
	} {
		r.Calls = nil
		if _, err := sendConfig(s, step.config); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(r.Calls, "systemctl reload systemd-networkd.service"); got != step.reloads {
			t.Errorf("%s: reloaded %v, want %v: %v", step.name, got, step.reloads, r.Calls)
		}
	}
}

// TestApplyConfigReloadsTimeServers checks that chrony reloads its sources only when the TimeSync's
// servers change, including a server's host, port or NTS. The setting for servers announced by DHCP
// belongs to chalkos-chrony-dhcp, which restarts instead.
func TestApplyConfigReloadsTimeServers(t *testing.T) {
	s, r := configServer(t)
	for _, step := range []struct {
		name, config string
		want         []string
	}{
		{"a TimeSync added", baseConfig + timeSyncConfig, []string{"chalkd chrony-reload-sources", "systemctl try-restart chalkos-chrony-dhcp.service"}},
		{"the same", baseConfig + timeSyncConfig, nil},
		{"DHCP's servers", baseConfig + strings.Replace(timeSyncConfig, "spec: {servers", "spec: {dhcp: true, servers", 1), []string{"systemctl try-restart chalkos-chrony-dhcp.service"}},
		{"another server", baseConfig + strings.Replace(timeSyncConfig, "ntp.lan", "ntp2.lan", 1), []string{"chalkd chrony-reload-sources", "systemctl try-restart chalkos-chrony-dhcp.service"}},
		{"another port", baseConfig + strings.Replace(timeSyncConfig, "{host: ntp.lan}", "{host: ntp2.lan, port: 4460}", 1), []string{"chalkd chrony-reload-sources", "systemctl try-restart chalkos-chrony-dhcp.service"}},
		{"NTS off", baseConfig + strings.Replace(timeSyncConfig, "{host: ntp.lan}", "{host: ntp2.lan, port: 4460, nts: false}", 1), []string{"chalkd chrony-reload-sources", "systemctl try-restart chalkos-chrony-dhcp.service"}},
		{"the same servers with another Demo", strings.Replace(baseConfig, "name: first", "name: second", 1) + strings.Replace(timeSyncConfig, "{host: ntp.lan}", "{host: ntp2.lan, port: 4460, nts: false}", 1), []string{"systemctl try-restart demo.service"}},
	} {
		r.Calls = nil
		if _, err := sendConfig(s, step.config); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range r.Calls {
			if !strings.HasPrefix(c, "systemctl show ") {
				got = append(got, c)
			}
		}
		if !slices.Equal(got, step.want) {
			t.Errorf("%s: commands %v, want %v", step.name, got, step.want)
		}
	}
}

// TestApplyConfigTakesEffectsAfterTheClientCancels checks that the effects go on when the client
// disconnects while one waits for readiness. The restart still runs.
func TestApplyConfigTakesEffectsAfterTheClientCancels(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s, r := configServer(t)
		writeContract(t, s, contract.EffectsFile, `{"reload": {"when": "true", "restart": ["demo.service"],
		  "waitFor": {"description": "the route", "argv": ["/nix/store/demo/bin/check-route"], "timeoutSeconds": 5}}}`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r.Rules = append([]tooltest.Rule{{Prefix: "/nix/store/demo/bin/check-route", Err: &tool.Error{Code: 75}, Times: 1}}, r.Rules...)
		r.Before = func(line string) {
			if strings.HasPrefix(line, "/nix/store/demo/bin/check-route") {
				cancel()
			}
		}
		if _, err := s.ApplyConfig(ctx, &nodev1.ApplyConfigRequest{Config: baseConfig}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
			t.Errorf("commands %v, want demo restarted", r.Calls)
		}
	})
}

// TestDeliveryContext checks what ends a delivery's context. The client's cancellation does not,
// but chalkd stopping does. The deadline is the earliest of the caller's, the trial's and
// effectsTimeout, so a trial's rollback keeps its own limit.
func TestDeliveryContext(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		now := time.Now()
		deadline := func(ctx context.Context) time.Duration {
			d, _ := ctx.Deadline()
			return d.Sub(now)
		}
		client, cancelClient := context.WithCancel(t.Context())
		lifetime, stop := context.WithCancel(t.Context())
		work, cancel := deliveryContext(client, lifetime, time.Time{})
		defer cancel()
		cancelClient()
		if work.Err() != nil || deadline(work) != effectsTimeout {
			t.Fatalf("after the client's cancellation: %v, deadline in %v", work.Err(), deadline(work))
		}
		stop()
		<-work.Done()
		if !errors.Is(work.Err(), context.Canceled) {
			t.Fatalf("after chalkd stopped: %v", work.Err())
		}

		rollback, cancelRollback := context.WithTimeout(t.Context(), trialRollbackTimeout)
		defer cancelRollback()
		work, cancel = deliveryContext(rollback, t.Context(), time.Time{})
		defer cancel()
		if deadline(work) != trialRollbackTimeout {
			t.Errorf("a rollback's deadline in %v, want %v", deadline(work), trialRollbackTimeout)
		}
		work, cancel = deliveryContext(t.Context(), t.Context(), now.Add(time.Minute))
		defer cancel()
		if deadline(work) != time.Minute {
			t.Errorf("a trial's deadline in %v, want a minute", deadline(work))
		}
	})
}

// TestTrialWithAHangingEffectRollsBackAtItsDeadline checks that an effect still waiting at the
// trial's deadline is stopped, and the trial rolls back.
func TestTrialWithAHangingEffectRollsBackAtItsDeadline(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s, r := configServer(t)
		stopTrials(t, s)
		// Only the config on trial makes this effect due, so the rollback does not wait for it.
		writeContract(t, s, contract.EffectsFile, `{"reload": {"when": "config[\"demo.example.org/v1alpha1\"].Demo.one.spec.name == \"second\"",
		  "restart": ["demo.service"],
		  "waitFor": {"description": "the route", "argv": ["/nix/store/demo/bin/check-route"], "timeoutSeconds": 60}}}`)
		r.Rules = append([]tooltest.Rule{{Prefix: "/nix/store/demo/bin/check-route", Err: &tool.Error{Code: 75}}}, r.Rules...)
		_, err := sendTrial(s, nextConfig, 10*time.Second)
		if err == nil || !strings.Contains(err.Error(), "effects did not finish within 10s") {
			t.Fatalf("trial = %v", err)
		}
		testwait.Eventually(t, "the rollback", func() bool { return !trialOpenOn(t, s) })
		if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) {
			t.Errorf("the node runs %s, want baseConfig's", v)
		}
	})
}

// TestChalkdStopCancelsTheEffects checks that a delivery's effects end when chalkd stops.
func TestChalkdStopCancelsTheEffects(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		s, r := configServer(t)
		lifetime, stop := context.WithCancel(t.Context())
		s.ResumeTrial(lifetime)
		writeContract(t, s, contract.EffectsFile, `{"reload": {"when": "true", "restart": ["demo.service"],
		  "waitFor": {"description": "the route", "argv": ["/nix/store/demo/bin/check-route"], "timeoutSeconds": 60}}}`)
		r.Rules = append([]tooltest.Rule{{Prefix: "/nix/store/demo/bin/check-route", Err: &tool.Error{Code: 75}}}, r.Rules...)
		r.Before = func(line string) {
			if strings.HasPrefix(line, "/nix/store/demo/bin/check-route") {
				stop()
			}
		}
		if _, err := sendConfig(s, baseConfig); err == nil || !strings.Contains(err.Error(), "chalkd stopped before the effects finished") {
			t.Fatalf("apply = %v", err)
		}
	})
}

// TestApplyConfigFailingReloadNamesTheUnit checks that the error has the unit whose reload failed,
// so an operator can reload it by hand. The restarts still run.
func TestApplyConfigFailingReloadNamesTheUnit(t *testing.T) {
	s, r := configServer(t)
	writeEffects(t, s, `{
	  "logger": {"outputs": ["demo"], "reload": ["logger.service"]},
	  "demo": {"outputs": ["demo"], "restart": ["demo.service"]}
	}`)
	r.Rules = append(r.Rules, tooltest.Rule{Prefix: "systemctl reload logger.service", Err: errors.New("exit status 1")})
	_, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	if err == nil || !strings.Contains(err.Error(), "reload logger.service: exit status 1; the delivery is applied, so reload logger.service by hand") {
		t.Fatalf("err = %v, want the reload named", err)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("commands = %v; a failed reload must not stop the restarts", r.Calls)
	}
}

// TestApplyConfigRestartsOnARuleThatFails checks that a rule that cannot be evaluated counts as
// true. An unneeded restart is better than a unit that runs on outdated config. The response has a
// warning with the reason, without the values the rule read.
func TestApplyConfigRestartsOnARuleThatFails(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, `{"demo": {"when": "config[\"demo.example.org/v1alpha1\"].Demo.one.spec.token.missing == \"s3cret\"", "restart": ["demo.service"]}}`)
	resp, err := sendConfig(s, baseConfig)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"the rule of effect demo: a rule cannot be evaluated: no such key; taking the effect all the same"}
	if !slices.Equal(resp.Warnings, want) {
		t.Errorf("warnings = %q, want %q", resp.Warnings, want)
	}
	if !slices.Contains(r.Calls, "systemctl try-restart demo.service") {
		t.Errorf("commands = %v", r.Calls)
	}
}

// TestApplyConfigComparesFactsBeforeAndAfter checks that a rule sees the facts from before the
// delivery as oldFacts and those from after it as facts. The fact here is the host name in the
// node.json that the delivery writes. The test server has no node.json at first, as after a boot
// whose config loader failed.
func TestApplyConfigComparesFactsBeforeAndAfter(t *testing.T) {
	s, r := configServer(t)
	if err := os.Remove(filepath.Join(s.Loader.RunDir, "node.json")); err != nil {
		t.Fatal(err)
	}
	writeContract(t, s, contract.FactsFile, `{"node": {"file": "`+filepath.Join(s.Loader.RunDir, "node.json")+`", "fields": ["hostname"]}}`)
	writeContract(t, s, contract.EffectsFile, `{"namer": {"when": "facts.node != oldFacts.node", "restart": ["namer.service"]}}`)
	for _, step := range []struct {
		name, config string
		restarts     bool
	}{
		{"the first node.json", baseConfig, true},
		{"the same", baseConfig, false},
		{"another host name", baseConfig + hostConfig("default", "h2"), true},
	} {
		r.Calls = nil
		if _, err := sendConfig(s, step.config); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(r.Calls, "systemctl try-restart namer.service"); got != step.restarts {
			t.Errorf("%s: restarted %v, want %v: %v", step.name, got, step.restarts, r.Calls)
		}
	}
}

// TestApplyConfigFailureToStoreRestartsNothing checks that no unit restarts if the new config
// cannot be written to the slot. The slot still has the old config, so a retry sees the change and
// makes the restarts.
func TestApplyConfigFailureToStoreRestartsNothing(t *testing.T) {
	s, r := configServer(t)
	slots := filepath.Dir(slotOf(t, s))
	// No new slot can be created in a read-only directory.
	if err := os.Chmod(slots, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slots, 0o755) })
	if _, err := sendConfig(s, nextConfig); err == nil || !strings.Contains(err.Error(), "store the config") {
		t.Fatalf("err = %v, want the slot's failure", err)
	}
	restart := "systemctl try-restart demo.service"
	if slices.Contains(r.Calls, restart) {
		t.Errorf("commands = %v, want nothing restarted", r.Calls)
	}
	if err := os.Chmod(slots, 0o755); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	if _, err := sendConfig(s, nextConfig); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, restart) {
		t.Errorf("the retry ran %v, want demo.service restarted", r.Calls)
	}
}

func TestStatusReportsConfigVersion(t *testing.T) {
	s, _ := configServer(t)
	if got := status(t, s).ConfigVersion; got != hashOf(t, baseConfig) {
		t.Errorf("config version = %q, want the hash of the delivered documents", got)
	}
}

// TestResetVolumeTakesConfig resets a volume as the delivered config defines it.
func TestResetVolumeTakesConfig(t *testing.T) {
	s, _ := configServer(t)
	reset := func(text string) error {
		_, err := s.ResetVolume(context.Background(), &nodev1.ResetVolumeRequest{Volume: "data", Config: text, FallbackSecret: "x"})
		return err
	}
	if err := reset(baseConfig); codeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "the node has no volume data") {
		t.Errorf("a volume the node lacks: %v", err)
	}
	if err := reset("kind: Nope\n"); codeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("invalid config: %v", err)
	}
}

// extraConfig returns baseConfig with the volume extra in the given format, on a separate disk.
func extraConfig(format string) string {
	return baseConfig + `---
apiVersion: storage.chalkos.dev/v1alpha1
kind: Volume
metadata: {name: extra}
spec: {disk: {serial: chalk-extra}, format: ` + format + `, mountPoint: /srv/extra}
`
}

// TestResetVolumeThroughConfig resets a volume through the RPC, as the delivered config
// defines it.
func TestResetVolumeThroughConfig(t *testing.T) {
	s, r := configServer(t)
	schemas := s.Loader.Contract.Schemas
	c, err := configure("n1", extraConfig("ext4"), schemas, config.Target{Platform: "metal"})
	if err != nil {
		t.Fatal(err)
	}
	var id identity.Identity
	if err := json.Unmarshal(c.Identity, &id); err != nil {
		t.Fatal(err)
	}
	section, err := json.Marshal(id.Storage)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Paths.StateDir, "storage")
	write(t, filepath.Join(dir, "storage.json"), string(section))
	writePins(t, s, systemPin(map[string]string{"var": varUUID}), extraPin(map[string]string{"extra": extraUUID}))
	writeIdentity(t, s, string(c.Identity))
	partitionLink(t, s, "vdb", "vdb1", "253:17", "1")
	r.Rules = []tooltest.Rule{
		{Prefix: "blkid -p -o export /dev/vdb", Err: &tool.Error{Command: "blkid", Code: 2}},
		{Prefix: "systemd-repart --dry-run=no --json=short --definitions=" + filepath.Join(dir, "disks", "extra"), Out: `[{"file":"` + filepath.Join(dir, "disks", "extra", "10-extra.conf") + `","uuid":"` + newUUID + `"}]`},
		{Prefix: "systemd-repart --dry-run=no --json=short --definitions=" + filepath.Join(dir, "disks", "system"), Out: `[{"file":"` + filepath.Join(dir, "disks", "system", "50-var.conf") + `","uuid":"` + varUUID + `"}]`},
		{Prefix: "blkid -p -o value -s TYPE", Out: "crypto_LUKS\n"},
		{Prefix: "cryptsetup luksDump --dump-json-metadata", Out: luksDump},
	}

	if _, err := s.ResetVolume(context.Background(), &nodev1.ResetVolumeRequest{Volume: "extra", Config: extraConfig("xfs"), FallbackSecret: secret}); err != nil {
		t.Fatal(err)
	}
	if !contains(r.Calls, "wipefs --all /dev/vdb1") || !contains(r.Calls, "systemctl start systemd-cryptsetup@extra.service srv-extra.mount") {
		t.Errorf("the volume was not wiped and created again: %v", r.Calls)
	}
	recorded, err := storage.ReadSection(filepath.Join(dir, "storage.json"))
	if err != nil || recorded.Volumes["extra"].Format != "xfs" {
		t.Errorf("recorded volume extra = %+v, %v; want it in the config's xfs", recorded.Volumes["extra"], err)
	}
}

// TestGetConfig checks that GetConfig returns the version and the delivered documents of the
// running slot, with hashes in place of the Secrets' values. The staged slot does not exist on a
// node without a staged image.
func TestGetConfig(t *testing.T) {
	s, _ := configServer(t)
	resp, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := config.ParseRedacted(strings.NewReader(resp.Documents))
	if err != nil {
		t.Fatal(err)
	}
	want, err := config.Parse(strings.NewReader(baseConfig))
	if err != nil {
		t.Fatal(err)
	}
	got, redacted := docs.Documents(), config.Redact(want).Documents()
	config.SortDocuments(got)
	config.SortDocuments(redacted)
	if resp.Version != hashOf(t, baseConfig) || !reflect.DeepEqual(got, redacted) {
		t.Errorf("config %q of version %s, want baseConfig as delivered", resp.Documents, resp.Version)
	}
	if strings.Contains(resp.Documents, "s3cret") || strings.Contains(resp.Documents, `"replicas"`) {
		t.Errorf("config = %s, want the secret hidden and no defaults", resp.Documents)
	}
	if _, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Staged: true}); codeOf(err) != connect.CodeNotFound {
		t.Errorf("staged: %v, want not found", err)
	}
}

// TestApplyConfigRetriesAFailedReload checks that a retry repeats a failed reload, although the
// slot already has the delivered config. The baseline that the retry compares with is readable only
// by root and has the Secrets' values as hashes. It is removed once a delivery is applied
// completely.
func TestApplyConfigRetriesAFailedReload(t *testing.T) {
	s, r := configServer(t)
	next := baseConfig + networkConfig
	r.Rules = []tooltest.Rule{{Prefix: "systemctl reload systemd-networkd.service", Err: errors.New("exit status 1")}}
	if _, err := sendConfig(s, next); err == nil || !strings.Contains(err.Error(), "reload systemd-networkd.service by hand") {
		t.Fatalf("err = %v, want the reload named", err)
	}
	info, err := os.Stat(s.Paths.EffectsBaseline)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("baseline: %v, %v; want it readable by root alone", info, err)
	}
	if b := readFile(t, s.Paths.EffectsBaseline); strings.Contains(b, "s3cret") || !strings.Contains(b, `"name":"first"`) {
		t.Errorf("baseline = %s, want the config before the delivery with its Secret hashed", b)
	}
	r.Rules, r.Calls = nil, nil
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl reload systemd-networkd.service") {
		t.Errorf("the retry ran %v, want networkd reloaded", r.Calls)
	}
	if _, err := os.Stat(s.Paths.EffectsBaseline); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("baseline after a delivery applied whole: %v", err)
	}
	r.Calls = nil
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.Calls, "systemctl reload systemd-networkd.service") {
		t.Errorf("the same config again ran %v", r.Calls)
	}
}

// TestApplyConfigReplacesATornBaseline checks a baseline that cannot be decoded, for example after
// a crash. chalkd logs the error, compares the delivery with the running slot, and records that as
// the new baseline.
func TestApplyConfigReplacesATornBaseline(t *testing.T) {
	s, r := configServer(t)
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	write(t, s.Paths.EffectsBaseline, `{"documents": [`)
	renamed := strings.Replace(baseConfig, "name: first", "name: second", 1)
	r.Rules = []tooltest.Rule{{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")}}
	if _, err := sendConfig(s, renamed); err == nil || !strings.Contains(err.Error(), "restart demo.service by hand") {
		t.Fatalf("err = %v, want demo restarted for the change from the running slot", err)
	}
	if !strings.Contains(logged.String(), "the baseline of the effects: ") || !strings.Contains(logged.String(), "comparing with the running slot") {
		t.Errorf("log = %q, want the torn baseline named", logged.String())
	}
	if _, found, err := readBaseline(s.Paths.EffectsBaseline); err != nil || !found || !strings.Contains(readFile(t, s.Paths.EffectsBaseline), `"name":"first"`) {
		t.Errorf("baseline = %s, %v; want the running slot's config", readFile(t, s.Paths.EffectsBaseline), err)
	}
}

// TestApplyConfigRefusesWithoutABaseline checks that a delivery is refused before it changes
// anything if its baseline cannot be written. Without a baseline, a retry after a partial failure
// would have nothing to compare with.
func TestApplyConfigRefusesWithoutABaseline(t *testing.T) {
	s, r := configServer(t)
	dir := filepath.Dir(s.Paths.EffectsBaseline)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	renamed := strings.Replace(baseConfig, "name: first", "name: second", 1)
	_, err := sendConfig(s, renamed)
	if codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "record the config, facts, outputs and kinds the effects compare with") {
		t.Fatalf("err = %v, want the baseline's failure", err)
	}
	if v, err := slot.Version(slotOf(t, s)); err != nil || v != hashOf(t, baseConfig) {
		t.Errorf("stored version = %q, %v; want the config from before", v, err)
	}
	if len(r.Calls) != 0 {
		t.Errorf("a refused delivery ran %v", r.Calls)
	}
}

// TestApplyConfigComparesWithTheConfigBeforeAFailure checks that a delivery after a partly failed
// one compares with the config from before the failure. The failed delivery renamed the Demo, so
// the rename still counts as a change and demo restarts.
func TestApplyConfigComparesWithTheConfigBeforeAFailure(t *testing.T) {
	s, r := configServer(t)
	renamed := strings.Replace(baseConfig, "name: first", "name: second", 1)
	r.Rules = []tooltest.Rule{{Prefix: "systemctl try-restart demo.service", Err: errors.New("exit status 1")}}
	if _, err := sendConfig(s, renamed); err == nil {
		t.Fatal("the failed restart went unreported")
	}
	r.Rules, r.Calls = nil, nil
	resp, err := sendConfig(s, renamed+timeSyncConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.RestartedUnits, []string{"chalkos-chrony-dhcp.service", "demo.service"}) {
		t.Errorf("restarted %v, want demo with the TimeSync's unit", resp.RestartedUnits)
	}
}

// TestApplyConfigReloadsNetworkdForUnitsThatDiffer checks that networkd reloads when its units
// differ from the rendered ones, even if the networkd documents are unchanged. This happens after a
// boot that failed to render the output.
func TestApplyConfigReloadsNetworkdForUnitsThatDiffer(t *testing.T) {
	s, r := configServer(t)
	next := baseConfig + networkConfig
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	dir := networkdOutput(t, s).Dir
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	if _, err := sendConfig(s, next); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.Calls, "systemctl reload systemd-networkd.service") {
		t.Errorf("ran %v, want networkd reloaded for the units rendered again", r.Calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "units.json")); err != nil {
		t.Errorf("the units are not rendered again: %v", err)
	}
}

// demoOutput returns an output of the Demo kind, owned by the test's user. Its renderer and check
// run the given shell commands.
func demoOutput(t *testing.T, s *Server, render, check string) outputs.Definition {
	t.Helper()
	d := outputs.Definition{
		Inputs: []string{"Demo"},
		Render: []string{shellScript(t, render)},
		Dir:    filepath.Join(s.Loader.Render.Root, "demo"),
		User:   strconv.Itoa(os.Getuid()),
		Group:  strconv.Itoa(os.Getgid()),
		Mode:   "0644",
	}
	if check != "" {
		d.Check = []string{shellScript(t, check)}
	}
	return d
}

// networkdOutput replaces the image's networkd output, whose renderer has its own tests in
// chalkos-render. Its files change exactly when the Network, NetDev and Link documents do.
func networkdOutput(t *testing.T, s *Server) outputs.Definition {
	t.Helper()
	d := demoOutput(t, s, `cat > "$OUT/units.json"`, "")
	d.Inputs = []string{"Link", "NetDev", "Network"}
	d.Dir = filepath.Join(filepath.Dir(filepath.Dir(s.Loader.Render.Root)), "systemd", "network")
	return d
}

// chronyOutput replaces the image's chrony output, whose template is covered by the image's
// examples. Its file changes exactly when the TimeSync's servers do, so a change of only spec.dhcp
// does not count.
func chronyOutput(t *testing.T, s *Server) outputs.Definition {
	t.Helper()
	d := demoOutput(t, s, `grep -o '"servers":\[[^]]*\]' > "$OUT/servers.sources" || true`, "")
	d.Inputs = []string{"TimeSync"}
	d.Dir = filepath.Join(s.Loader.Render.Root, "chrony")
	return d
}

// shellScript writes an executable script with the given shell commands and returns its path.
func shellScript(t *testing.T, commands string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -e\n"+commands+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeOutputs declares the image's outputs at the test server's path.
func writeOutputs(t *testing.T, s *Server, defs map[string]outputs.Definition) {
	t.Helper()
	data, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	writeContract(t, s, contract.OutputsFile, string(data))
}

// TestApplyConfigRestartsOnChangedOutputs checks that units restart when an output of their effect
// changed. An output also counts as changed when a Secret its documents reference changes, because
// a rotated password changes no file. The built-in effects restart a unit by their rules.
func TestApplyConfigRestartsOnChangedOutputs(t *testing.T) {
	for name, c := range map[string]struct {
		next string
		want []string
	}{
		"unchanged":                  {baseConfig, nil},
		"a Secret a Demo references": {strings.Replace(baseConfig, "token: s3cret", "token: n3w", 1), []string{"demo.service"}},
		"a Demo":                     {strings.Replace(baseConfig, "name: first", "name: second", 1), []string{"demo.service"}},
		"a TimeSync added":           {baseConfig + timeSyncConfig, []string{"chalkos-chrony-dhcp.service"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			resp, err := sendConfig(s, c.next)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(resp.RestartedUnits, c.want) {
				t.Errorf("restarted %v, want %v", resp.RestartedUnits, c.want)
			}
		})
	}
}

// TestApplyConfigRefusesAnOutputThatFails checks that a failing renderer or check refuses the
// delivery before anything changes. The error has the output and the exit status, and the status
// records it. The program's standard error goes only to the journal, because it can echo the
// documents.
func TestApplyConfigRefusesAnOutputThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		render, check, want string
	}{
		"a renderer": {`echo "rendering second" >&2; grep -q first`, "", "output demo: its renderer failed (exit 1); see the node's journal"},
		"a check":    {`cat > "$OUT/demo.json"`, `echo "rejected second" >&2; grep -q first "$OUT/demo.json"`, "output demo: its check refused the rendered files (exit 1); see the node's journal"},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := configServer(t)
			writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, tc.render, tc.check)})
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			before := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json"))
			_, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1))
			if codeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "second") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if !strings.Contains(logged.String(), "second") {
				t.Errorf("the journal lacks the program's stderr: %s", logged.String())
			}
			if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) || len(r.Calls) != 0 {
				t.Errorf("stored %s, ran %v", v, r.Calls)
			}
			if got := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json")); got != before {
				t.Errorf("the output the node serves changed to %s", got)
			}
			if _, err := os.Stat(s.Paths.EffectsBaseline); !os.IsNotExist(err) {
				t.Errorf("a refused delivery left its baseline: %v", err)
			}
			st, err := outputs.ReadStatus(s.Loader.Render.Root)
			if err != nil || st["demo"].Error != strings.TrimPrefix(tc.want, "output demo: ") || st["demo"].Hash == "" {
				t.Errorf("status = %+v, %v", st, err)
			}
		})
	}
}

// TestApplyConfigRefusesAsTheChecker checks that a delivery and the image's checker refuse the same
// config in the same way. The cases are a set the translation refuses and an output whose renderer
// fails.
func TestApplyConfigRefusesAsTheChecker(t *testing.T) {
	for name, tc := range map[string]struct {
		next   string
		stage  check.Stage
		reason reason.Reason
	}{
		"an invalid set": {baseConfig + "---\napiVersion: demo.example.org/v1alpha1\nkind: Demo\nmetadata: {name: one}\nspec: {name: twice}\n", check.StageConfig, reason.ConfigRefused},
		"a renderer":     {strings.Replace(baseConfig, "name: first", "name: second", 1), check.StageOutputs, reason.Reason{}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := configServer(t)
			writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `exit 3`, "")})
			c := s.Loader.Contract
			img := check.Image{Schemas: c.Schemas, Target: config.Target{Platform: "metal"}, ChangeRules: mustRules(t, c), Outputs: c.Outputs, Renderer: s.Loader.Render}
			docs, err := config.Parse(strings.NewReader(tc.next))
			if err != nil {
				t.Fatal(err)
			}
			_, checked := check.Run(context.Background(), img, check.Input{Node: "n1", Delivered: config.Redact(docs), Facts: func(_, _ config.Redacted) rules.Facts { return nil }})
			r, ok := errors.AsType[*check.Refusal](checked)
			if !ok || r.Stage != tc.stage {
				t.Fatalf("check.Run: %v", checked)
			}
			_, delivered := sendConfig(s, tc.next)
			ce, ok := rpcErr(delivered)
			if !ok {
				t.Fatalf("the delivery: %v", delivered)
			}
			// The checker's refusal must have the same text and reason as the running image's. A
			// failing renderer has no reason.
			rr, _ := r.ReasonDetail()
			want := s.imageRefusal(&checkv1.Refusal{Stage: string(r.Stage), Message: r.Message, Reason: rr.Name, Domain: rr.Domain}, "", nil)
			if ce.Message() != want.Error() || ce.Code() != codeOf(want) || reasonOf(delivered) != tc.reason || reasonOf(want) != tc.reason {
				t.Errorf("the delivery is refused with %v, the checker's refusal reads %v", ce, want)
			}
		})
	}
}

// TestApplyConfigWithoutConfigKeepsAFailingOutput checks a delivery without config, such as one of
// only the node's trust. It renders the documents the node already has. A failing output is
// therefore recorded in the status and the journal, but does not refuse the delivery.
func TestApplyConfigWithoutConfigKeepsAFailingOutput(t *testing.T) {
	s, _ := configServer(t)
	writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `echo "rendering first" >&2; exit 4`, "")})
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	before := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json"))
	if _, err := s.ApplyConfig(context.Background(), &nodev1.ApplyConfigRequest{Trust: withClusterCAs(s, s.Certificate.ClusterCA())}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "output demo: its renderer failed (exit 4)") {
		t.Errorf("the journal lacks the failure: %s", logged.String())
	}
	if got := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json")); got != before {
		t.Errorf("the output the node serves changed to %s", got)
	}
	st, err := outputs.ReadStatus(s.Loader.Render.Root)
	if err != nil || st["demo"].Error != "its renderer failed (exit 4); see the node's journal" || st["demo"].Hash == "" {
		t.Errorf("status = %+v, %v", st, err)
	}
}

// TestApplyConfigSwapsOutputsAfterTheSlot checks that the outputs are replaced only after the slot
// is written. A delivery that fails before that leaves the served files as they were. A retry
// compares with the baseline and still renders, swaps and restarts.
func TestApplyConfigSwapsOutputsAfterTheSlot(t *testing.T) {
	s, r := configServer(t)
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	slots := filepath.Dir(slotOf(t, s))
	if err := os.Chmod(slots, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfig(s, next); err == nil || !strings.Contains(err.Error(), "store the config") {
		t.Fatalf("err = %v, want the slot to fail", err)
	}
	if got := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json")); strings.Contains(got, "second") {
		t.Errorf("swapped the output before the slot: %s", got)
	}
	if err := os.Chmod(slots, 0o755); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	resp, err := sendConfig(s, next)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resp.RestartedUnits, []string{"demo.service"}) {
		t.Errorf("restarted %v", resp.RestartedUnits)
	}
	if got := readFile(t, filepath.Join(s.Loader.Render.Root, "demo", "demo.json")); !strings.Contains(got, "second") {
		t.Errorf("the output = %s", got)
	}
}

// TestApplyConfigStartsFailedUnits checks that a failed unit is started again with the new config,
// such as one that found no document of its kind at boot. try-restart would not start it. Active
// and inactive units get try-restart, so a stopped unit stays stopped.
func TestApplyConfigStartsFailedUnits(t *testing.T) {
	for state, want := range map[string][]string{
		"failed":   {"systemctl reset-failed demo.service", "systemctl restart demo.service"},
		"active":   {"systemctl try-restart demo.service"},
		"inactive": {"systemctl try-restart demo.service"},
	} {
		t.Run(state, func(t *testing.T) {
			s, r := configServer(t)
			r.Rules = append(r.Rules, tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value demo.service", Out: state + "\n"})
			if _, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1)); err != nil {
				t.Fatal(err)
			}
			var restarts []string
			for _, c := range r.Calls {
				if strings.HasPrefix(c, "systemctl ") && !strings.HasPrefix(c, "systemctl show ") {
					restarts = append(restarts, c)
				}
			}
			if !slices.Equal(restarts, want) {
				t.Errorf("commands = %v, want %v", restarts, want)
			}
		})
	}
}

// TestApplyConfigStartsFailedUnitsItReloads checks that a failed unit of a reload is started again
// after reset-failed, because systemctl does not reload a failed unit. An example is a firewall
// whose ruleset nft refused at boot. An inactive unit stays inactive.
func TestApplyConfigStartsFailedUnitsItReloads(t *testing.T) {
	for state, want := range map[string][]string{
		"failed":   {"systemctl reset-failed demo.service", "systemctl restart demo.service"},
		"active":   {"systemctl reload demo.service"},
		"inactive": nil,
	} {
		t.Run(state, func(t *testing.T) {
			s, r := configServer(t)
			writeContract(t, s, contract.EffectsFile, `{"demo": {"outputs": ["demo"], "reload": ["demo.service"]}}`)
			r.Rules = append(r.Rules, tooltest.Rule{Prefix: "systemctl show --property=ActiveState --value demo.service", Out: state + "\n"})
			resp, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1))
			if err != nil {
				t.Fatal(err)
			}
			var acts []string
			for _, c := range r.Calls {
				if strings.HasPrefix(c, "systemctl ") && !strings.HasPrefix(c, "systemctl show ") {
					acts = append(acts, c)
				}
			}
			if !slices.Equal(acts, want) {
				t.Errorf("commands = %v, want %v", acts, want)
			}
			if restarted := state == "failed"; restarted != slices.Equal(resp.RestartedUnits, []string{"demo.service"}) {
				t.Errorf("restarted %v", resp.RestartedUnits)
			}
		})
	}
}

// TestApplyConfigRefusesEffectsThatDoNotCompile checks that a delivery fails before it changes
// anything if a rule in the running image's effects does not compile.
func TestApplyConfigRefusesEffectsThatDoNotCompile(t *testing.T) {
	s, r := configServer(t)
	writeContract(t, s, contract.EffectsFile, `{"demo": {"when": "config ==", "restart": ["demo.service"]}}`)
	_, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1))
	if codeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), `the running image's effects: effect demo: rule "config =="`) {
		t.Fatalf("err = %v", err)
	}
	if v, _ := slot.Version(slotOf(t, s)); v != hashOf(t, baseConfig) || len(r.Calls) != 0 {
		t.Errorf("stored %s, ran %v", v, r.Calls)
	}
}

// TestStatusReportsOutputs checks that Status lists each output with the hash of its served files.
// It also shows why the last render failed, until a render succeeds.
func TestStatusReportsOutputs(t *testing.T) {
	s, _ := configServer(t)
	writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `cat > "$OUT/demo.json"`, "")})
	first := status(t, s).Outputs
	if len(first) != 1 || first[0].Name != "demo" || len(first[0].Hash) != 64 || first[0].Error != "" {
		t.Fatalf("outputs = %v", first)
	}
	writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `cat > "$OUT/demo.json"`, `grep -q first "$OUT/demo.json"`)})
	if _, err := sendConfig(s, strings.Replace(baseConfig, "name: first", "name: second", 1)); err == nil {
		t.Fatal("the check passed")
	}
	got := status(t, s).Outputs
	if len(got) != 1 || got[0].Hash != first[0].Hash || got[0].Error != "its check refused the rendered files (exit 1); see the node's journal" {
		t.Errorf("outputs after a refused delivery = %v", got)
	}
	if _, err := sendConfig(s, strings.Replace(baseConfig, "token: s3cret", "token: n3w", 1)); err != nil {
		t.Fatal(err)
	}
	if got := status(t, s).Outputs; len(got) != 1 || got[0].Hash != first[0].Hash || got[0].Error != "" {
		t.Errorf("outputs after a delivery = %v", got)
	}
}

// TestStatusToleratesACorruptOutputStatus checks that an unreadable status file makes every output
// show as not rendered yet. The next render replaces the file.
func TestStatusToleratesACorruptOutputStatus(t *testing.T) {
	s, _ := configServer(t)
	writeOutputs(t, s, map[string]outputs.Definition{"demo": demoOutput(t, s, `cat > "$OUT/demo.json"`, "")})
	write(t, filepath.Join(s.Loader.Render.Root, ".status.json"), "{")
	if got := status(t, s).Outputs; len(got) != 1 || got[0].Name != "demo" || got[0].Hash != "" || got[0].Error != "" {
		t.Errorf("outputs = %v", got)
	}
}

// TestApplyConfigKeepsThePreviousConfig checks that the replaced config is kept as the running
// image's previous one. Status reports its version and GetConfig returns it. Delivering the same
// config again does not replace it.
func TestApplyConfigKeepsThePreviousConfig(t *testing.T) {
	s, _ := configServer(t)
	status := func() *nodev1.StatusResponse {
		t.Helper()
		resp, err := s.Status(context.Background(), &nodev1.StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if v := status().PreviousConfigVersion; v != "" {
		t.Errorf("previous version before any delivery = %q", v)
	}
	if _, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Previous: true}); codeOf(err) != connect.CodeNotFound {
		t.Errorf("previous config before any delivery: %v, want not found", err)
	}
	next := strings.Replace(baseConfig, "name: first", "name: second", 1)
	for range 2 {
		if _, err := sendConfig(s, next); err != nil {
			t.Fatal(err)
		}
		if st := status(); st.ConfigVersion != hashOf(t, next) || st.PreviousConfigVersion != hashOf(t, baseConfig) {
			t.Errorf("status names config %s and previous %s, want next and baseConfig", st.ConfigVersion, st.PreviousConfigVersion)
		}
	}
	resp, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Previous: true})
	if err != nil || resp.Version != hashOf(t, baseConfig) || !strings.Contains(resp.Documents, `"name":"first"`) || strings.Contains(resp.Documents, "s3cret") {
		t.Errorf("previous config = %+v, %v; want baseConfig with its secret hidden", resp, err)
	}
	if _, err := s.GetConfig(context.Background(), &nodev1.GetConfigRequest{Previous: true, Staged: true}); codeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("staged and previous: %v, want invalid argument", err)
	}
}
