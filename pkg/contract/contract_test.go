package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/config"
)

const builtin = "../../pkg/schema/schematest/fixtures/builtin"

// newDir creates a contract directory with the schemas of the built-in kinds and the given files,
// by name.
func newDir(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, SchemasDir), os.DirFS(builtin)); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// vaultSchema is the schema of a withheld kind. Its documents, and the values their secretRefs
// refer to, stay with chalkd.
const vaultSchema = `{
	"$schema": "https://json-schema.org/draft/2020-12/schema",
	"title": "Vault", "type": "object",
	"properties": {
		"apiVersion": {"const": "demo.example.org/v1alpha1"}, "kind": {"const": "Vault"},
		"metadata": {"type": "object"}, "spec": {"type": "object"}
	},
	"x-chalkos-kind": {"group": "demo.example.org", "version": "v1alpha1", "kind": "Vault", "multiple": true, "withheld": true}
}`

// vaultFile is the name of the Vault kind's schema file.
const vaultFile = "demo.example.org_v1alpha1_Vault.json"

// newWithheldDir is like newDir but adds the schema of the withheld kind Vault.
func newWithheldDir(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := newDir(t, files)
	if err := os.WriteFile(filepath.Join(dir, SchemasDir, vaultFile), []byte(vaultSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoad(t *testing.T) {
	effects, err := os.ReadFile("../../test/fixtures/kinds/effects.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := newDir(t, map[string]string{
		FactsFile:       `{"cluster": {"file": "/state/chalktest/cluster.json"}, "share": {"file": "/state/chalktest/share.json"}}`,
		EffectsFile:     string(effects),
		ServicesFile:    `{"demo.service": {"kinds": ["TimeSync"]}}`,
		OutputsFile:     `{"demo": {"inputs": ["TimeSync"], "render": ["/nix/store/x-demo/bin/render"], "dir": "/run/demo", "user": "root", "group": "root", "mode": "0644"}}`,
		ValidatorsFile:  `{"demo": {"inputs": ["TimeSync"], "program": ["/nix/store/x-demo/bin/validate"]}}`,
		DiagnosticsFile: `{"links": {"description": "The node's links.", "command": ["/nix/store/x-iproute2/bin/ip", "-json", "link"], "role": "reader", "timeout": "10s"}}`,
		SecretsFile:     `{"apiVersion": "secrets.chalkos.dev/v1alpha1", "flavor": "chalktest"}`,
	})
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if set, err := c.Rules(); c.Dir != dir || c.Schemas == nil || err != nil || len(set.Programs) == 0 {
		t.Errorf("the schemas and their rules: %+v, %v", c, err)
	}
	if len(c.Facts) != 2 || len(c.Services) != 1 || len(c.Outputs) != 1 || len(c.Validators) != 1 || len(c.Diagnostics) != 1 {
		t.Errorf("the definitions: %+v", c)
	}
	if !strings.Contains(string(c.Secrets), `"flavor": "chalktest"`) {
		t.Errorf("the material declarations: %q", c.Secrets)
	}
	compiled, err := c.EffectRules()
	if err != nil || len(c.Effects) == 0 || len(compiled) == 0 {
		t.Fatalf("effects %d, effect rules %d, %v", len(c.Effects), len(compiled), err)
	}
	for i := 1; i < len(compiled); i++ {
		if compiled[i-1].Name >= compiled[i].Name {
			t.Errorf("the effect rules are not in the order of their names: %s, %s", compiled[i-1].Name, compiled[i].Name)
		}
	}
}

// TestLoadWithoutDefinitions loads a directory that only has schemas. The missing files declare
// nothing.
func TestLoadWithoutDefinitions(t *testing.T) {
	c, err := Load(newDir(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Facts == nil || c.Effects == nil || c.Services == nil || c.Outputs == nil || c.Validators == nil || c.Diagnostics == nil || c.Secrets != nil {
		t.Errorf("a contract of schemas alone: %+v", c)
	}
	// An empty secrets.json must differ from a missing one, because chalkctl's preflight refuses
	// it.
	if c, err := Load(newDir(t, map[string]string{SecretsFile: ""})); err != nil || c.Secrets == nil || len(c.Secrets) != 0 {
		t.Errorf("an empty secrets.json: %#v, %v", c.Secrets, err)
	}
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "the image's schemas: ") {
		t.Errorf("a directory without schemas: %v", err)
	}
}

// TestLoadRefuses checks that the error lists every file, including facts.json, with definitions
// that chalkd could not use.
func TestLoadRefuses(t *testing.T) {
	dir := newDir(t, map[string]string{
		FactsFile:       `{"probe": {"command": ["probe"]}}`,
		OutputsFile:     `{"demo": {"inputs": ["TimeSync"], "render": ["/nix/store/x-demo/bin/render"], "dir": "/run/chalkos/other", "user": "root", "group": "root", "mode": "0644"}}`,
		ValidatorsFile:  `{"demo": {"inputs": [], "program": ["/nix/store/x-demo/bin/validate"]}}`,
		DiagnosticsFile: `{"Links": {"description": "The node's links.", "command": ["/nix/store/x-iproute2/bin/ip"], "role": "reader", "timeout": "10s"}}`,
		ServicesFile:    `[]`,
	})
	_, err := Load(dir)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		filepath.Join(dir, FactsFile) + ": fact probe: ",
		filepath.Join(dir, OutputsFile) + ": output demo: ",
		filepath.Join(dir, ValidatorsFile) + ": validator demo: ",
		filepath.Join(dir, DiagnosticsFile) + ": diagnostic Links: ",
		filepath.Join(dir, ServicesFile) + ": ",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v\nwant one with %q", err, want)
		}
	}
}

// TestLoadRefusesWithheldKinds checks that an output and a validator may not read Vault, a withheld
// kind. It also checks that a unit may not be granted Secret and must have a valid unit name.
func TestLoadRefusesWithheldKinds(t *testing.T) {
	dir := newWithheldDir(t, map[string]string{
		ServicesFile:   `{"demo": {"kinds": ["TimeSync", "Vault"]}, "secrets": {"kinds": ["Secret"]}, "..": {"kinds": []}}`,
		OutputsFile:    `{"demo": {"inputs": ["Vault"], "render": ["/nix/store/x-demo/bin/render"], "dir": "/run/demo", "user": "root", "group": "root", "mode": "0644"}}`,
		ValidatorsFile: `{"demo": {"inputs": ["Vault"], "program": ["/nix/store/x-demo/bin/validate"]}}`,
	})
	_, err := Load(dir)
	for _, want := range []string{
		filepath.Join(dir, ServicesFile) + ": service ..: the name is no unit's name",
		filepath.Join(dir, ServicesFile) + ": service secrets: it is granted Secret documents",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v\nwant one with %q", err, want)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ServicesFile), []byte(`{"demo": {"kinds": ["TimeSync", "Vault"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Load(dir)
	if err != nil && strings.Contains(err.Error(), ServicesFile) {
		t.Errorf("a unit granted Vault is refused: %v", err)
	}
	for _, want := range []string{
		filepath.Join(dir, OutputsFile) + ": output demo: the image withholds Vault documents",
		filepath.Join(dir, ValidatorsFile) + ": validator demo: the image withholds Vault documents",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v\nwant one with %q", err, want)
		}
	}
}

// TestRulesThatDoNotCompile checks that a contract with invalid rules can be loaded, and that the
// error appears when the rules are first used.
func TestRulesThatDoNotCompile(t *testing.T) {
	dir := newDir(t, map[string]string{EffectsFile: `{"demo": {"when": "config ==", "restart": ["demo.service"]}}`})
	name := filepath.Join(dir, SchemasDir, "time.chalkos.dev_v1alpha1_TimeSync.json")
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var sch map[string]any
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatal(err)
	}
	sch["x-chalkos-kind"].(map[string]any)["rules"] = []any{map[string]any{"rule": "documents =="}}
	raw, _ = json.Marshal(sch)
	if err := os.WriteFile(name, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Rules(); err == nil || !strings.Contains(err.Error(), "TimeSync: rule ") {
		t.Errorf("Rules = %v", err)
	}
	if _, err := c.EffectRules(); err == nil || !strings.Contains(err.Error(), `effect demo: rule "config =="`) {
		t.Errorf("EffectRules = %v", err)
	}
}

// TestLoadRenderRoot checks that the outputs' dirs must be below the given root.
func TestLoadRenderRoot(t *testing.T) {
	dir := newDir(t, map[string]string{
		OutputsFile: `{"demo": {"inputs": ["TimeSync"], "render": ["/nix/store/x-demo/bin/render"], "dir": "/tmp/run/chalkos/outputs/demo", "user": "root", "group": "root", "mode": "0644"}}`,
	})
	if _, err := Load(dir); err == nil {
		t.Error("an output's dir outside /run: no error")
	}
	if _, err := Load(dir, RenderRoot("/tmp/run/chalkos/outputs")); err != nil {
		t.Error(err)
	}
}

func TestFromSchemas(t *testing.T) {
	entries, err := os.ReadDir(builtin)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if files[e.Name()], err = os.ReadFile(filepath.Join(builtin, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	c, err := FromSchemas(files)
	if err != nil {
		t.Fatal(err)
	}
	if set, err := c.Rules(); c.Schemas == nil || err != nil || len(set.Programs) == 0 {
		t.Errorf("FromSchemas = %+v, %v", c, err)
	}
	if _, err := FromSchemas(map[string][]byte{"x.yaml": nil}); err == nil {
		t.Error("a file that is no schema: no error")
	}
}

// A Contract that was not made by Load can also compile its rules. Without schemas it has none, and
// nothing panics.
func TestZeroContractHasNoRules(t *testing.T) {
	var c Contract
	set, err := c.Rules()
	if err != nil || set == nil || len(set.Programs) != 0 {
		t.Errorf("Rules = %v, %v", set, err)
	}
	effects, err := c.EffectRules()
	if err != nil || len(effects) != 0 {
		t.Errorf("EffectRules = %v, %v", effects, err)
	}
}

// TestLoadRefusesWithheldKindOfOneVersion checks that a kind is withheld if only one version of its
// schema says so, even if another version is read later.
func TestLoadRefusesWithheldKindOfOneVersion(t *testing.T) {
	dir := newWithheldDir(t, map[string]string{
		OutputsFile: `{"demo": {"inputs": ["Vault"], "render": ["/nix/store/x-demo/bin/render"], "dir": "/run/demo", "user": "root", "group": "root", "mode": "0644"}}`,
	})
	raw, err := os.ReadFile(filepath.Join(dir, SchemasDir, vaultFile))
	if err != nil {
		t.Fatal(err)
	}
	var sch map[string]any
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatal(err)
	}
	sch["properties"].(map[string]any)["apiVersion"] = map[string]any{"const": "demo.example.org/v1alpha2"}
	kind := sch["x-chalkos-kind"].(map[string]any)
	kind["version"] = "v1alpha2"
	kind["withheld"] = false
	raw, _ = json.Marshal(sch)
	if err := os.WriteFile(filepath.Join(dir, SchemasDir, "demo.example.org_v1alpha2_Vault.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, OutputsFile) + ": output demo: the image withholds Vault documents"
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v\nwant one with %q", err, want)
	}
}

func TestLoadNodeCertificate(t *testing.T) {
	c, err := Load(newDir(t, map[string]string{
		NodeCertificateFile: `{"renewVia": {"endpoint": "'api-' + node.name", "port": "chalkd"}}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	via := c.NodeCertificate.RenewVia
	if via == nil || via.Port != "chalkd" {
		t.Fatalf("renewVia %+v", via)
	}
	if name, err := via.Endpoint(config.Redact(nil), "n1"); err != nil || name != "api-n1" {
		t.Errorf("Endpoint = %q, %v", name, err)
	}
	if c, err := Load(newDir(t, nil)); err != nil || c.NodeCertificate.RenewVia != nil {
		t.Errorf("without the file: %+v, %v", c.NodeCertificate, err)
	}
	for file, want := range map[string]string{
		`{"renewVia": {"endpoint": "1", "port": ""}}`:                "yields int, not string",
		`{"renewVia": {"endpoint": "'a'", "port": "", "host": "x"}}`: "unknown field",
	} {
		if _, err := Load(newDir(t, map[string]string{NodeCertificateFile: file})); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
}

func TestLoadStatusFiles(t *testing.T) {
	c, err := Load(newDir(t, map[string]string{
		StatusFilesFile: `{"certificates": {"apiserver": {"file": "/var/lib/acme/pki/apiserver.crt", "optional": true}},
			"trusts": {"acme-ca": {"files": ["/var/lib/acme/pki/ca.crt"], "issuingLeaf": "/var/lib/acme/pki/apiserver.crt"}}}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if f := c.StatusFiles; !f.Certificates["apiserver"].Optional || f.Trusts["acme-ca"].IssuingLeaf != "/var/lib/acme/pki/apiserver.crt" {
		t.Errorf("status files %+v", f)
	}
	for file, want := range map[string]string{
		`{"certificates": {"node": {"file": "/x"}}}`:            `certificate "node": the name is the node's own`,
		`{"certificates": {"material ca": {"file": "/x"}}}`:     `certificate "material ca": the name is the node's own`,
		`{"certificates": {"a": {"file": "x.crt"}}}`:            `"x.crt" is no absolute path`,
		`{"trusts": {"a": {"files": []}}}`:                      "trust a: it names no file",
		`{"trusts": {"a": {"files": ["/x"], "issuing": "/y"}}}`: "unknown field",
	} {
		if _, err := Load(newDir(t, map[string]string{StatusFilesFile: file})); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", file, err, want)
		}
	}
}

func TestLoadFlavorFacts(t *testing.T) {
	c, err := Load(newDir(t, map[string]string{FlavorFactsFile: `{"version": "1.37.3"}`}))
	if err != nil || string(c.FlavorFacts) != `{"version": "1.37.3"}` {
		t.Errorf("facts %s, %v", c.FlavorFacts, err)
	}
	if c, err := Load(newDir(t, nil)); err != nil || c.FlavorFacts != nil {
		t.Errorf("without the file: %s, %v", c.FlavorFacts, err)
	}
	for _, bad := range []string{`[]`, `"x"`, `{`, `null`} {
		if _, err := Load(newDir(t, map[string]string{FlavorFactsFile: bad})); err == nil || !strings.Contains(err.Error(), "not a JSON object") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
