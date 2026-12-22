package chalkbuild

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// comparisonImage puts the field under spec.key in a one-kind image.
func comparisonImage(t *testing.T, field string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "schemas"), 0755); err != nil {
		t.Fatal(err)
	}
	data := `{"x-chalkos-kind":{"group":"app.example.org","version":"v1","kind":"App","withheld":true},"properties":{"spec":{"type":"object","properties":{"key":` + field + `}}}}`
	if err := os.WriteFile(filepath.Join(dir, "schemas", "app.example.org_v1_App.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCompare(t *testing.T) {
	old := comparisonImage(t, `{"type":"string","default":"sensitive-old"}`)
	next := comparisonImage(t, `{"type":"string","default":"sensitive-new"}`)
	saved := filepath.Join(t.TempDir(), "saved.yaml")
	const header = "apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: "
	write := func(content string) {
		if err := os.WriteFile(saved, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(header + "{}\n---\n" + header + "{key: sensitive-value}\n")
	status, out, stderr := run("compare", "--check", "--json", old, next, saved)
	if status != 1 || !json.Valid([]byte(out)) || strings.Contains(out+stderr, "sensitive") || !strings.Contains(out, `"changed":["spec.key"]`) || !strings.Contains(out, `"changed":[]`) {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	status, out, stderr = run("compare", "--check", old, old, saved)
	if status != 0 || !strings.Contains(out, "Contract changes 0, saved documents 2") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	write(header + "{key: [sensitive-value]}\n")
	status, out, stderr = run("compare", "--check", old, next, saved)
	if status != 1 || !strings.Contains(out, "previousValid=false") || strings.Contains(out+stderr, "sensitive") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
	write("sensitive: [")
	status, out, stderr = run("compare", old, next, saved)
	if status != 1 || strings.Contains(out+stderr, "sensitive") {
		t.Fatalf("%d %s %s", status, out, stderr)
	}
}

// A passing example cannot establish that a changed pattern accepts all old strings.
func TestComparePattern(t *testing.T) {
	old := comparisonImage(t, `{"type":"string","pattern":"^[a-z]+$"}`)
	next := comparisonImage(t, `{"type":"string","pattern":"^[a-c]+$"}`)
	saved := filepath.Join(t.TempDir(), "saved.yaml")
	if err := os.WriteFile(saved, []byte("apiVersion: app.example.org/v1\nkind: App\nmetadata: {name: demo}\nspec: {key: abc}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{old, next}, {old, next, saved}} {
		status, out, stderr := run(append([]string{"compare", "--check"}, args...)...)
		if status != 1 || !strings.Contains(out, "unverified app.example.org/App spec.key") || !strings.Contains(stderr, "cannot establish compatibility") {
			t.Fatalf("%d %s %s", status, out, stderr)
		}
	}
}

func TestCompareUnionsWithoutExamples(t *testing.T) {
	for _, tc := range []struct{ name, before, after, blocked string }{
		{"required in nullable object", `{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"null"}]}`, `{"anyOf":[{"type":"null"},{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}]}`, "breaking app.example.org/App spec.key.a field now required"},
		{"nullable nested format", `{"anyOf":[{"type":"integer"},{"type":"string","format":"ip"}]}`, `{"anyOf":[{"type":"null"},{"anyOf":[{"type":"string","format":"ip"},{"type":"integer"}]}]}`, ""},
		{"new array", `{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"anyOf":[{"type":"string"},{"type":"null"},{"type":"array","items":{"type":"string"}}]}`, ""},
		{"new map", `{"anyOf":[{"type":"string"},{"type":"null"}]}`, `{"anyOf":[{"type":"object","additionalProperties":{"type":"integer"}},{"type":"string"},{"type":"null"}]}`, ""},
		{"singleton types", `{"type":"string","pattern":"^a"}`, `{"anyOf":[{"type":["string"],"pattern":"^a"},{"type":["null"]}]}`, ""},
		{"changed nested format", `{"anyOf":[{"type":"integer"},{"type":"string","format":"ip"}]}`, `{"anyOf":[{"anyOf":[{"type":"string","format":"ipv4"},{"type":"integer"}]},{"type":"null"}]}`, "unverified app.example.org/App spec.key format changed"},
		{"narrower array", `{"anyOf":[{"type":"array"},{"type":"null"}]}`, `{"anyOf":[{"type":"null"},{"type":"array","items":{"type":"string"}}]}`, "breaking app.example.org/App spec.key[] type tightened"},
		{"narrower map", `{"anyOf":[{"type":"object"},{"type":"null"}]}`, `{"anyOf":[{"type":"object","additionalProperties":{"type":"integer"}},{"type":"null"}]}`, "breaking app.example.org/App spec.key.<name> type tightened"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, out, stderr := run("compare", "--check", comparisonImage(t, tc.before), comparisonImage(t, tc.after))
			want := 0
			if tc.blocked != "" {
				want = 1
			}
			if status != want || !strings.Contains(out, tc.blocked) {
				t.Fatalf("status %d, want %d with %q: %s %s", status, want, tc.blocked, out, stderr)
			}
		})
	}
}

func TestCompareIndependentNullableFields(t *testing.T) {
	const alternatives = `{"anyOf":[
		{"type":"object","required":["tag"],"properties":{"tag":{"const":"a"},"value":FIRST}},
		{"type":"object","required":["tag"],"properties":{"tag":{"const":"b"},"value":SECOND}}
	]}`
	const text = `{"type":"string"}`
	const nullable = `{"type":["string","null"]}`
	const nested = `{"anyOf":[{"type":"string"},{"type":"null"}]}`
	const restricted = `{"type":"string","anyOf":[{"type":"string"},{"type":"null"}]}`
	image := func(t *testing.T, first, second string) string {
		t.Helper()
		return comparisonImage(t, strings.NewReplacer("FIRST", first, "SECOND", second).Replace(alternatives))
	}
	for _, tc := range []struct {
		name, first, second, nextFirst, nextSecond string
		want                                       int
	}{
		{"first loses null", nullable, text, text, text, 1},
		{"second loses null", text, nullable, text, text, 1},
		{"both lose null", nullable, nullable, text, text, 1},
		{"nested loses null", nested, text, restricted, text, 1},
		{"nested null excluded by parent", restricted, text, text, text, 0},
		{"another alternative still accepts null", nullable, nullable, text, nullable, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, out, stderr := run("compare", "--check", image(t, tc.first, tc.second), image(t, tc.nextFirst, tc.nextSecond))
			if status != tc.want || strings.Count(out, "breaking app.example.org/App spec.key.value null no longer accepted") != tc.want {
				t.Fatalf("status %d, want %d: %s %s", status, tc.want, out, stderr)
			}
		})
	}
}
