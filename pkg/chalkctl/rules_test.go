package chalkctl

import (
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// greetingSchema defines a Greeting kind with three rules. The kind's rule refuses a message longer
// than 12 characters. One rule of the message field refuses a change from the node's message. The
// other reads a fact, so chalkctl cannot check it.
const greetingSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "properties": {
    "apiVersion": {"const": "greeting.example.org/v1alpha1"},
    "kind": {"const": "Greeting"},
    "metadata": {"type": "object", "properties": {"name": {"type": "string"}}},
    "spec": {"type": "object", "properties": {
      "message": {"type": "string", "x-chalkos-rules": [
        {"rule": "self == oldSelf", "message": "the message is fixed", "takes": "refuse"},
        {"rule": "facts.never", "message": "a fact chalkctl cannot read", "takes": "refuse"}
      ]},
      "loud": {"type": "boolean", "default": false}
    }}
  },
  "x-chalkos-kind": {"group": "greeting.example.org", "version": "v1alpha1", "kind": "Greeting", "multiple": false,
    "rules": [{"rule": "documents.all(n, size(documents[n].spec.message) <= 12)", "message": "a message has at most 12 characters", "takes": "refuse"}]}
}`

func greetings(t *testing.T, text string) []config.Document {
	t.Helper()
	docs, err := config.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

func greeting(message string) string {
	return "apiVersion: greeting.example.org/v1alpha1\nkind: Greeting\nmetadata: {name: hello}\nspec: {message: " + message + "}\n"
}

// schemasContract returns the contract of an image with the given schema files and flavor facts.
func schemasContract(t *testing.T, files map[string][]byte, facts []byte) (sdk.Contract, error) {
	t.Helper()
	return sdk.SchemaContract(nil, files, facts)
}

// A contract is refused if its flavor facts are not a JSON object.
func TestSchemaContractRefusesFactsOfNoObject(t *testing.T) {
	_, err := schemasContract(t, map[string][]byte{"greeting.example.org_v1alpha1_Greeting.json": []byte(greetingSchema)}, []byte(`[1]`))
	if err == nil || !strings.Contains(err.Error(), "not a JSON object") {
		t.Errorf("SchemaContract = %v, want a refusal", err)
	}
}

// chalkctl checks the image's rules that do not read facts. Without the node's config it checks
// only the kind's rules. With the config, as the node serves it, it also checks the field rules
// that compare with it.
func TestCheckRules(t *testing.T) {
	c, err := schemasContract(t, map[string][]byte{"greeting.example.org_v1alpha1_Greeting.json": []byte(greetingSchema)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		next, old string
		want      string
	}{
		{"valid", greeting("hi"), "", ""},
		{"too long", greeting("greetings-to-everyone"), "", "the config is refused: a message has at most 12 characters"},
		{"changed without the node's config", greeting("bye"), "", ""},
		{"changed", greeting("bye"), greeting("hi"), `the config is refused: Greeting/hello: spec.message: the message is fixed`},
		{"unchanged", greeting("hi"), greeting("hi") + "---\napiVersion: gone.example.org/v1\nkind: Gone\nmetadata: {name: x}\nspec: {}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var old config.Redacted
			if tc.old != "" {
				old = config.Redact(greetings(t, tc.old))
			}
			next := greetings(t, tc.next)
			filled, err := c.Image.Schemas.Default(next[0].Object)
			if err != nil {
				t.Fatal(err)
			}
			next[0].Object = filled
			err = sdk.CheckRules(c, config.Redact(next), old, "n1")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// addonSchema defines an Addon with a rule that forbids changing its objects.
const addonSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "properties": {
    "apiVersion": {"const": "kubernetes.chalkos.dev/v1alpha1"},
    "kind": {"const": "Addon"},
    "metadata": {"type": "object", "properties": {"name": {"type": "string"}}},
    "spec": {"type": "object", "properties": {
      "objects": {"type": "array", "items": {"type": "object"}, "x-chalkos-rules": [
        {"rule": "self == oldSelf", "message": "the objects are fixed", "takes": "refuse"}
      ]}
    }}
  },
  "x-chalkos-kind": {"group": "kubernetes.chalkos.dev", "version": "v1alpha1", "kind": "Addon", "multiple": true}
}`

func addon(token string) string {
	return "apiVersion: kubernetes.chalkos.dev/v1alpha1\nkind: Addon\nmetadata: {name: a}\nspec:\n  objects:\n" +
		"  - {apiVersion: v1, kind: Secret, metadata: {name: k}, stringData: {token: " + token + "}}\n"
}

// The node serves the Kubernetes Secrets in an Addon hashed. A rule that compares an Addon with the
// node's therefore sees hashed values on both sides, as it does on the node.
func TestCheckRulesHashesAddonSecrets(t *testing.T) {
	c, err := schemasContract(t, map[string][]byte{"kubernetes.chalkos.dev_v1alpha1_Addon.json": []byte(addonSchema)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		node, want string
	}{
		{"test", ""},
		{"other", `the config is refused: Addon/a: spec.objects: the objects are fixed`},
	} {
		served := config.Redact(greetings(t, addon(tc.node)))
		err := sdk.CheckRules(c, config.Redact(greetings(t, addon("test"))), served, "n1")
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("node token %s: err = %v, want %q", tc.node, err, tc.want)
		}
	}
}
