package kinddiff

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

func contract(t *testing.T, name, version, properties string) *schema.Schemas {
	t.Helper()
	raw := fmt.Sprintf(`{"x-chalkos-kind":{"group":"app.example.org","version":%q,"kind":%q},"type":"object","properties":{"spec":{"type":"object","properties":{%s}}}}`, version, name, properties)
	s, err := schema.LoadFiles(map[string][]byte{"app.example.org_" + version + "_" + name + ".json": []byte(raw)})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestChanges(t *testing.T) {
	for _, test := range []struct{ old, next, path, severity, what string }{
		{`"mode":{"type":"string"}`, "", "spec.mode", Breaking, "field removed"},
		{"", `"mode":{"default":"private"}`, "spec.mode", review, "default changed"},
		{`"mode":{"enum":["a","b"]}`, `"mode":{"enum":["a"]}`, "spec.mode", Breaking, "enum tightened"},
		{`"n":{"minimum":9007199254740992}`, `"n":{"minimum":9007199254740993}`, "spec.n", Breaking, "minimum tightened"},
		{`"n":{"type":"integer"}`, `"n":{"type":"integer","x-chalkos-rules":[{"rule":"self == oldSelf","description":"private"}]}`, "spec.n", review, "x-chalkos-rules changed"},
		{`"target":{"type":"string"}`, `"target":{"type":"string","x-chalkos-ref":{"apiVersion":"app.example.org/v1","kind":"App"}}`, "spec.target", review, "reference changed"},
		{`"o":{"type":"object"}`, `"o":{"type":"object","required":["n"]}`, "spec.o.n", Breaking, "field now required"},
	} {
		t.Run(test.what, func(t *testing.T) {
			a, b := contract(t, "App", "v1", test.old), contract(t, "App", "v1", test.next)
			changes, err := Compare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(changes)
			if strings.Contains(string(data), "private") {
				t.Fatal("exposed schema values")
			}
			for _, c := range changes {
				if c.Kind == "app.example.org/App" && c.Path == test.path && c.Severity == test.severity && c.Change == test.what && c.Guidance != "" {
					return
				}
			}
			t.Fatalf("got %+v", changes)
		})
	}
}

func TestIdentity(t *testing.T) {
	a := contract(t, "App", "v1", "")
	for _, test := range []struct {
		name, version string
		count         int
	}{
		{"App", "v1", 0}, {"App", "v2", 1}, {"Renamed", "v1", 2},
	} {
		changes, err := Compare(a, contract(t, test.name, test.version, ""))
		if err != nil || len(changes) != test.count || len(changes) > 0 && changes[0].Severity != Breaking {
			t.Fatalf("%+v %v", changes, err)
		}
	}
}

func TestEffectiveDefaultsAndFallback(t *testing.T) {
	a := contract(t, "App", "v1", `"mode":{"default":"private","enum":["private","old"]}`)
	b := contract(t, "App", "v1", `"mode":{"default":"new","enum":["private","new"]}`)
	for _, test := range []struct {
		spec           string
		valid, changed bool
	}{
		{`{}`, true, true}, {`{"mode":"private"}`, true, false}, {`{"mode":"old"}`, false, false},
	} {
		docs, err := config.Parse(strings.NewReader("apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: " + test.spec))
		if err != nil {
			t.Fatal(err)
		}
		before, _ := json.Marshal(docs)
		got := Evaluate(a, b, "saved", docs[0])
		after, _ := json.Marshal(docs)
		if !got.PreviousValid || got.CandidateValid != test.valid || (len(got.Changed) > 0) != test.changed || test.changed && !reflect.DeepEqual(got.Changed, []string{"spec.mode"}) || string(before) != string(after) {
			t.Fatalf("%s: %+v", test.spec, got)
		}
	}
}

func TestEnumOrderAndNumericTypes(t *testing.T) {
	a := contract(t, "App", "v1", `"mode":{"enum":["a","b"]},"limit":{"type":"number"}`)
	b := contract(t, "App", "v1", `"mode":{"enum":["b","a"]},"limit":{"type":"integer"}`)
	changes, err := Compare(a, b)
	if err != nil || len(changes) != 1 || changes[0].Path != "spec.limit" || changes[0].Severity != Breaking {
		t.Fatalf("%+v %v", changes, err)
	}
}

func TestWithheld(t *testing.T) {
	a := contract(t, "App", "v1", "")
	b, err := schema.LoadFiles(map[string][]byte{"app.example.org_v1_App.json": []byte(`{"x-chalkos-kind":{"group":"app.example.org","version":"v1","kind":"App","withheld":true},"type":"object","properties":{"spec":{"type":"object","properties":{}}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Compare(a, b)
	if err != nil || len(changes) != 1 || changes[0].Change != "withheld changed" {
		t.Fatalf("%+v %v", changes, err)
	}
}

func TestConstraintChanges(t *testing.T) {
	for _, tc := range []struct{ before, after, path, severity string }{
		{"true", "false", "spec.v", Breaking},
		{"false", "true", "spec.v", review},
		{`{"type":"array"}`, `{"type":"array","items":{"type":"string"}}`, "spec.v[]", Breaking},
		{`{"type":"object"}`, `{"type":"object","additionalProperties":{"type":"string"}}`, "spec.v.<name>", Breaking},
		{`{"type":"array"}`, `{"type":"array","items":{}}`, "", ""},
		{`{"type":"object","additionalProperties":true}`, `{"type":"object","additionalProperties":{}}`, "", ""},
		{`{"type":"object","additionalProperties":false}`, `{"type":"object","additionalProperties":{"type":"string"}}`, "spec.v.<name>", review},
		{`{"type":["string","number"]}`, `{"type":"string"}`, "spec.v", Breaking},
		{`{"type":"number"}`, `{"type":["integer","null"]}`, "spec.v", Breaking},
		{`{"type":"integer"}`, `{"type":["number","null"]}`, "spec.v", review},
		{`{"enum":[1,{"n":[1.25]}]}`, `{"enum":[{"n":[1.250]},1.0]}`, "", ""},
		{`{"enum":[9007199254740993]}`, `{"enum":[9007199254740992]}`, "spec.v", Breaking},
		{`{"pattern":"^[a-z]+$"}`, `{"pattern":"^[a-c]+$"}`, "spec.v", Unverified},
	} {
		t.Run(tc.after, func(t *testing.T) {
			a, b := contract(t, "App", "v1", `"v":`+tc.before), contract(t, "App", "v1", `"v":`+tc.after)
			got, err := Compare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			if tc.path == "" && len(got) == 0 {
				return
			}
			if len(got) != 1 || got[0].Path != tc.path || got[0].Severity != tc.severity {
				t.Errorf("%s to %s: %+v", tc.before, tc.after, got)
			}
		})
	}
}

func TestEffectiveDecimal(t *testing.T) {
	docs, err := config.Parse(strings.NewReader("apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: {}"))
	if err != nil {
		t.Fatal(err)
	}
	a := contract(t, "App", "v1", `"n":{"default":1.5}`)
	for _, number := range []string{"1.50", "1.6"} {
		b := contract(t, "App", "v1", `"n":{"default":`+number+`}`)
		got := Evaluate(a, b, "saved", docs[0])
		if !got.PreviousValid || !got.CandidateValid || (len(got.Changed) > 0) != (number == "1.6") {
			t.Errorf("%s: %+v", number, got)
		}
	}
}

func TestCollectionAndStringConstraints(t *testing.T) {
	for _, tc := range []struct{ before, after, want string }{
		{`{"anyOf":[{"type":"string"},{"type":"integer"}]}`, `{"anyOf":[{"type":"null"},{"type":"string"}]}`, Breaking},
		{`{"anyOf":[{"type":"object"},{"type":"null"}]}`, `{"anyOf":[{"type":"object","required":["a"]},{"type":"object"},{"type":"null"}]}`, ""},
		{`{"type":"string"}`, `{"anyOf":[{"type":"object","required":["a"]},{"type":"string"}]}`, ""},
		{`{"anyOf":[{"type":"integer"},{"type":"null"}]}`, `{"anyOf":[{"type":"integer"},{"type":"null"},{"type":"string","format":"ip"}]}`, ""},
		{`{"type":"string","pattern":"^a"}`, `{"anyOf":[{"type":["string"],"pattern":"^ab"},{"type":"null"}]}`, Unverified},
		{`{"anyOf":[{"type":["object","array"]},{"type":"null"}]}`, `{"anyOf":[{"type":"null"},{"type":["array","object"],"required":["x"]}]}`, Breaking},
		{`{"anyOf":[{"type":"array"},{"type":"object"}]}`, `{"anyOf":[{"type":"object"},{"type":"array","items":false}]}`, Breaking},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"enum":["x"]}`, Breaking},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `false`, Breaking},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"enum":["x",null]}`, ""},
		{`{"type":"string","format":"ip"}`, `{"anyOf":[{"type":"null"},{"type":"string","format":"ip"}]}`, ""},
		{`{"type":"string","format":"ip"}`, `{"anyOf":[{"type":"null"},{"type":"string","format":"ipv4"}]}`, Unverified},
		{`{"additionalProperties":false}`, `{"additionalProperties":{"anyOf":[{"type":"string","format":"ip"},{"type":"null"}]}}`, ""},
		{`{"type":"string","additionalProperties":{"type":"string"}}`, `{"type":"string","additionalProperties":false}`, ""},
		{`{"type":"string"}`, `{"type":"string","items":{"type":"object","additionalProperties":false}}`, ""},
		{`{"type":"string"}`, `{"type":["string","array"],"items":{"type":"number"}}`, ""},
		{`{"type":["string","array"]}`, `{"type":["string","array"],"items":false}`, Breaking},
		{`{"type":"object","additionalProperties":false}`, `{"type":"object","additionalProperties":{"type":"object","additionalProperties":{"type":"string"}}}`, ""},
		{`{"type":"array","items":false}`, `{"type":"array","items":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}}}}`, ""},
		{`{"type":"string"}`, `{"type":"string","format":"ip"}`, Unverified},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"type":"string"}`, Breaking},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"anyOf":[{"type":"boolean"},{"type":"string"}]}`, Breaking},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"anyOf":[{"type":"null"},{"type":"string"}]}`, ""},
	} {
		t.Run(tc.after, func(t *testing.T) {
			a, b := contract(t, "App", "v1", `"v":`+tc.before), contract(t, "App", "v1", `"v":`+tc.after)
			changes, err := Compare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			for _, c := range changes {
				if c.Severity == Breaking || c.Severity == Unverified {
					got = c.Severity
				}
			}
			if got != tc.want {
				t.Errorf("%s to %s: %+v", tc.before, tc.after, changes)
			}
		})
	}
}

func TestUnionOrder(t *testing.T) {
	a := contract(t, "App", "v1", `"v":{"anyOf":[{"type":"string","format":"ip"},{"type":"integer"},{"type":"null"}]}`)
	b := contract(t, "App", "v1", `"v":{"anyOf":[{"type":["null"]},{"type":["integer"]},{"type":["string"],"format":"ip"}]}`)
	changes, err := Compare(a, b)
	if err != nil || len(changes) != 0 {
		t.Fatalf("reordered branches: %+v, %v", changes, err)
	}
}

func TestUnionConstraintChangesType(t *testing.T) {
	a := contract(t, "App", "v1", `"v":{"anyOf":[{"type":"string","minimum":1},{"type":"number"}]}`)
	b := contract(t, "App", "v1", `"v":{"anyOf":[{"type":"number","minimum":1},{"type":"string"}]}`)
	changes, err := Compare(a, b)
	if err != nil || len(changes) != 1 || changes[0].Path != "spec.v" || changes[0].Severity != review {
		t.Fatalf("want review when minimum starts applying to numbers, got %+v, %v", changes, err)
	}
}
