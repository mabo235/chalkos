package chalkd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/identity"
	"github.com/chalkos-dev/chalkos/pkg/imagecheck"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// noFacts are the facts of a node where every fact is null.
type noFacts struct{}

func (noFacts) Fact(string, map[string]any) (any, error) { return nil, nil }

// checkWith runs chalkd check with the image of st, for the node n1 on metal, and returns the
// result for text.
func checkWith(t *testing.T, s *Server, st dirStore, text string) *checkv1.Result {
	t.Helper()
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	delivered, err := imagecheck.Encode(config.Redact(docs))
	if err != nil {
		t.Fatal(err)
	}
	res, err := imagecheck.Local{Check: s.Check}.Run(context.Background(), imagecheck.Image{Store: st.Dir(), System: "/nix/store/x"},
		&checkv1.Input{Node: "n1", Platform: "metal", Delivered: delivered}, noFacts{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// chalkd check translates the config with the schemas of the image's system. The result has the
// identity and the documents, with the image's defaults and hashed secret values.
func TestCheckGivesTheDocumentsAndTheIdentity(t *testing.T) {
	s, _ := configServer(t)
	res := checkWith(t, s, imageWith(t, s, fixtureSchemas(t), ""), baseConfig)
	if res.GetRefusal() != nil || res.GetError() != "" {
		t.Fatalf("result = %v", res)
	}
	docs, err := imagecheck.Decode(res.GetDocuments())
	if err != nil {
		t.Fatal(err)
	}
	var demo, secret config.Document
	for _, d := range docs {
		switch d.Kind {
		case "Demo":
			demo = d
		case "Secret":
			secret = d
		}
	}
	if demo.Object["spec"].(map[string]any)["mode"] != "safe" {
		t.Errorf("Demo = %v, want the schema's default mode", demo.Object)
	}
	if data, _ := json.Marshal(secret.Object); strings.Contains(string(data), "s3cret") {
		t.Errorf("Secret = %s, want its value hashed", data)
	}
	var id identity.Identity
	if err := json.Unmarshal([]byte(res.GetIdentity()), &id); err != nil || id.Hostname != "n1" || id.Platform != "metal" {
		t.Errorf("identity = %s, %v", res.GetIdentity(), err)
	}
}

// chalkd check refuses config that the image's schemas do not accept, as a delivery does. It
// returns an error when it cannot read the image's own files.
func TestCheckRefuses(t *testing.T) {
	s, _ := configServer(t)
	withoutDemo := fixtureSchemas(t)
	delete(withoutDemo, "demo.example.org_v1alpha1_Demo.json")
	res := checkWith(t, s, imageWith(t, s, withoutDemo, ""), baseConfig)
	if r := res.GetRefusal(); r.GetStage() != "config" || r.GetDomain() != reason.Core || r.GetReason() != reason.ConfigRefused.Name || strings.HasPrefix(r.GetMessage(), "the config") || !strings.Contains(r.GetMessage(), `does not accept kind "Demo"`) {
		t.Errorf("refusal = %v", r)
	}
	broken := imageWith(t, s, nil, "")
	if err := os.RemoveAll(filepath.Join(string(broken), "nix/store/x/etc/chalkos/schemas")); err != nil {
		t.Fatal(err)
	}
	if res := checkWith(t, s, broken, baseConfig); !strings.HasPrefix(res.GetError(), "the image's schemas: ") {
		t.Errorf("result = %v, want the image's error", res)
	}
}

// refusingImage returns the store of an image that refuses certain names of Demo documents. A rule
// refuses the name refuse, the validator veto refuses the name veto, and the renderer of the output
// demo fails for the name fail.
func refusingImage(t *testing.T, s *Server) dirStore {
	t.Helper()
	files := fixtureSchemas(t)
	demo := "demo.example.org_v1alpha1_Demo.json"
	rule := `"x-chalkos-rules": [{"rule": "self != 'refuse'", "message": "the name refuses"}],`
	files[demo] = []byte(strings.Replace(string(files[demo]), `"name": { "type": "string", "description"`, `"name": { "type": "string", `+rule+` "description"`, 1))
	if !strings.Contains(string(files[demo]), "the name refuses") {
		t.Fatal("the Demo schema took no rule")
	}
	st := imageWith(t, s, files, "")
	render := filepath.Join(t.TempDir(), "render")
	write(t, render, "#!/bin/sh\n! grep -q '\"fail\"'\n")
	if err := os.Chmod(render, 0o755); err != nil {
		t.Fatal(err)
	}
	outputs, err := json.Marshal(map[string]any{"demo": map[string]any{
		"inputs": []string{"Demo"}, "render": []string{render}, "dir": "/run/demo",
		"user": strconv.Itoa(os.Getuid()), "group": strconv.Itoa(os.Getgid()), "mode": "0644",
	}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(string(st), "nix/store/x/etc/chalkos/outputs.json"), string(outputs))
	validate := filepath.Join(t.TempDir(), "validate")
	write(t, validate, "#!/bin/sh\nif grep -q '\"veto\"'; then echo '{\"refusals\": [{\"kind\": \"Demo\", \"name\": \"one\", \"path\": \"spec.name\", \"message\": \"the name is vetoed\"}]}'; fi\n")
	if err := os.Chmod(validate, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(string(st), "nix/store/x/etc/chalkos/validators.json"), `{"veto": {"inputs": ["Demo"], "program": ["`+validate+`"]}}`)
	return st
}

// chalkd check refuses config by the image's rules, validators and renderers. Each refusal has the
// stage, the translated identity and the reason a client gets from the node. The reason is
// CONFIG_REFUSED for rules and validators, and empty for a renderer that fails.
func TestCheckRefusesByRulesAndOutputs(t *testing.T) {
	s, _ := configServer(t)
	st := refusingImage(t, s)
	if res := checkWith(t, s, st, baseConfig); res.GetRefusal() != nil || res.GetError() != "" || len(res.GetDocuments()) == 0 {
		t.Fatalf("result = %v, want a pass", res)
	}
	for name, want := range map[string]struct {
		stage, message string
		reason         reason.Reason
	}{
		"refuse": {"rules", "the name refuses", reason.ConfigRefused},
		"veto":   {"validators", "the config is refused: Demo/one: spec.name: the name is vetoed", reason.ConfigRefused},
		"fail":   {"outputs", "output demo: its renderer failed (exit 1)", reason.Reason{}},
	} {
		res := checkWith(t, s, st, strings.Replace(baseConfig, "name: first", "name: "+name, 1))
		r := res.GetRefusal()
		got := reason.Reason{Domain: r.GetDomain(), Name: r.GetReason()}
		if r.GetStage() != want.stage || got != want.reason || !strings.Contains(r.GetMessage(), want.message) || res.GetIdentity() == "" {
			t.Errorf("%s: result = %v, want a refusal of %s with the identity", name, res, want.stage)
		}
	}
}
