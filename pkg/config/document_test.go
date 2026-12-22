package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func parseDocs(t *testing.T, yaml string) []Document {
	t.Helper()
	docs, err := Parse(strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

func TestParseKeepsATimestampLikeValueVerbatim(t *testing.T) {
	docs := parseDocs(t, "apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec: {when: 2024-01-01}\n")
	spec := docs[0].Object["spec"].(map[string]any)
	if spec["when"] != "2024-01-01" {
		t.Errorf("when = %#v, want the string \"2024-01-01\"", spec["when"])
	}
}

func TestParseKeepsABigIntegerExact(t *testing.T) {
	docs := parseDocs(t, "apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec: {n: 123456789012345678901234567890}\n")
	spec := docs[0].Object["spec"].(map[string]any)
	if spec["n"] != json.Number("123456789012345678901234567890") {
		t.Errorf("n = %#v", spec["n"])
	}
}

func TestParseRejectsANumericKey(t *testing.T) {
	_, err := Parse(strings.NewReader("apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  80: oops\n"))
	if err == nil || !strings.Contains(err.Error(), "document 1, line 5: key 80 is not a string; quote it") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseAcceptsAQuotedNumericKey(t *testing.T) {
	docs := parseDocs(t, "apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  \"80\": ok\n")
	spec := docs[0].Object["spec"].(map[string]any)
	if spec["80"] != "ok" {
		t.Errorf("spec[80] = %#v", spec["80"])
	}
}

func TestParseCanonicalisesIntegers(t *testing.T) {
	docs := parseDocs(t, "apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\n"+
		"spec: {hex: 0x7b, oct: 0o17, sep: 1_000, neg: -0x10, big: 123456789012345678901234567890}\n")
	spec := docs[0].Object["spec"].(map[string]any)
	for key, want := range map[string]json.Number{"hex": "123", "oct": "15", "sep": "1000", "neg": "-16", "big": "123456789012345678901234567890"} {
		if spec[key] != want {
			t.Errorf("%s = %#v, want %s", key, spec[key], want)
		}
	}
}

// A float with an integer value is written in plain digits, as FromObject keeps it. Any other float
// is written as JSON.
func TestParseCanonicalisesFloats(t *testing.T) {
	docs := parseDocs(t, "apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\n"+
		"spec: {plain: 1.25, exact: 0.1000000000000000000001, exp: 1e3, frac: 15e-2, whole: 2.0, plus: +1.5, dot: .5}\n")
	spec := docs[0].Object["spec"].(map[string]any)
	for key, want := range map[string]json.Number{"plain": "1.25", "exact": "0.1000000000000000000001", "exp": "1000", "frac": "15e-2", "whole": "2", "plus": "1.5", "dot": "0.5"} {
		if spec[key] != want {
			t.Errorf("%s = %#v, want %s", key, spec[key], want)
		}
	}
}

func TestParseRejectsNonFiniteFloats(t *testing.T) {
	_, err := Parse(strings.NewReader("apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  n: .inf\n"))
	if err == nil || !strings.Contains(err.Error(), "document 1, line 5") {
		t.Fatalf("err = %v", err)
	}
}

// A hex port becomes the decimal number that chrony's output is rendered from.
func TestAHexPortTranslates(t *testing.T) {
	s, err := NewSet(mustParse(t, minimal+"---\napiVersion: time.chalkos.dev/v1alpha1\nkind: TimeSync\nmetadata: {name: t}\n"+
		"spec: {servers: [{host: ntp.example.org, port: 0x7b}]}\n"), allSchemas(t))
	if err != nil {
		t.Fatal(err)
	}
	d, ok := s.One("TimeSync")
	if !ok {
		t.Fatal("no TimeSync")
	}
	servers := d.Object["spec"].(map[string]any)["servers"].([]any)
	if port := servers[0].(map[string]any)["port"]; fmt.Sprint(port) != "123" {
		t.Errorf("port = %#v, want 123", port)
	}
}

func TestParseRefusesAliases(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		// A self-referencing alias used to recurse until the stack overflowed and killed the
		// process.
		"cycle": {"a: &a [*a]\n", "document 1, line 1: aliases (*a) are not supported"},
		// Ten aliases per level, six levels deep, used to expand to a million nodes.
		"blow-up": {
			"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n" +
				"  a: &a [x,x,x,x,x,x,x,x,x,x]\n  b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]\n" +
				"  c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]\n  d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]\n" +
				"  e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]\n  f: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e,*e]\n",
			"document 1, line 6: aliases (*a) are not supported",
		},
		"value": {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: &n a}\nspec: {name: *n}\n", "document 1, line 4: aliases (*n) are not supported"},
		"key":   {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  &k port: 1\n  *k : 2\n", "document 1, line 6: aliases (*k) are not supported"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParseRefusesDuplicateKeys(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"block":  {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  port: 1\n  port: 2\n", "document 1, line 6: key port appears twice"},
		"flow":   {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec: {port: 1, port: 2}\n", "document 1, line 4: key port appears twice"},
		"quoted": {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\nspec:\n  port: 1\n  \"port\": 2\n", "document 1, line 6: key port appears twice"},
		"second": {"apiVersion: x.example.org/v1\nkind: X\nmetadata: {name: a}\n---\napiVersion: x.example.org/v1\nkind: X\nkind: Y\n", "document 2, line 7: key kind appears twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
