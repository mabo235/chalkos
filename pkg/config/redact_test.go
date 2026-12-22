package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const withSecrets = `
apiVersion: chalkos.dev/v1alpha1
kind: Secret
metadata: {name: demo}
spec: {data: {token: s3cret}}
---
apiVersion: bundle.example.org/v1alpha1
kind: Bundle
metadata: {name: apps}
spec:
  objects:
    - {apiVersion: v1, kind: Secret, metadata: {name: s}, data: {k: dg==}, stringData: {p: plain}}
    - {apiVersion: v1, kind: ConfigMap, metadata: {name: c}, data: {k: visible}}
    - {apiVersion: v1, kind: List, items: [{apiVersion: v1, kind: Secret, metadata: {name: l}, data: {k: bGlzdA==}}, {apiVersion: v1, kind: ConfigMap, metadata: {name: lc}, data: {k: shown}}]}
    - {apiVersion: v1, kind: secret, metadata: {name: lower}, stringData: {p: hidden}}
    - {apiVersion: v1, kind: SecretList, items: [{apiVersion: v1, kind: SECRET, metadata: {name: up}, data: {k: deep}}]}
    - {apiVersion: /v1, kind: Secret, metadata: {name: slash}, data: {k: c2xhc2g=}}
---
apiVersion: chalkos.dev/v1alpha1
kind: Host
metadata: {name: default}
spec: {hostname: h1}
`

func sum(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:])
}

// TestRedact checks that the values of Secrets and of embedded Secret objects are replaced by their
// SHA-256, as Hash does. Embedded ones are found in list items too, with the kind in other casing
// and with the apiVersion /v1. Everything else is kept, and the input does not change.
func TestRedact(t *testing.T) {
	docs := parseDocs(t, withSecrets)
	before, err := json.Marshal(docs[1].Object)
	if err != nil {
		t.Fatal(err)
	}
	got := Redact(docs).docs
	text, err := json.Marshal([]any{got[0].Object, got[1].Object, got[2].Object})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"token":"` + sum("s3cret") + `"`, `"k":"` + sum("dg==") + `"`, `"p":"` + sum("plain") + `"`, `"k":"visible"`, `"k":"shown"`, `"k":"` + sum("bGlzdA==") + `"`, `"p":"` + sum("hidden") + `"`, `"k":"` + sum("deep") + `"`, `"k":"` + sum("c2xhc2g=") + `"`, `"hostname":"h1"`} {
		if !strings.Contains(string(text), want) {
			t.Errorf("redacted %s, want it to hold %s", text, want)
		}
	}
	for _, secret := range []string{"s3cret", "dg==", "plain", "bGlzdA==", "hidden", "deep", "c2xhc2g="} {
		if strings.Contains(string(text), `"`+secret+`"`) {
			t.Errorf("redacted %s holds %s", text, secret)
		}
	}
	if after, _ := json.Marshal(docs[1].Object); string(after) != string(before) {
		t.Errorf("the input changed: %s", after)
	}
	// Redacting the same documents gives the same result, so redacted sets can be compared instead
	// of the originals.
	if !reflect.DeepEqual(Redact(docs).docs, got) {
		t.Error("redacting the same documents again differs")
	}
}

// TestSecretField checks which fields are reported as containing values that Redact replaces.
func TestSecretField(t *testing.T) {
	docs := parseDocs(t, withSecrets)
	for _, tc := range []struct {
		doc  int
		path string
		want bool
	}{
		{0, "spec.data.token", true},
		{0, "spec.data", true},
		{0, "metadata.name", false},
		{1, "spec.objects.0.data.k", true},
		{1, "spec.objects.0.stringData.p", true},
		{1, "spec.objects.0.metadata.name", false},
		{1, "spec.objects.1.data.k", false},
		{1, "spec.objects.2.items.0.data.k", true},
		{1, "spec.objects.2.items.1.data.k", false},
		{1, "spec.objects.2.items", false},
		{1, "spec.objects.3.stringData.p", true},
		{1, "spec.objects.4.items.0.data.k", true},
		{1, "spec.objects.4.items.0.metadata.name", false},
		{1, "spec.objects.5.data.k", true},
		{2, "spec.hostname", false},
	} {
		if got := SecretField(docs[tc.doc], strings.Split(tc.path, ".")); got != tc.want {
			t.Errorf("SecretField(%s, %s) = %v, want %v", docs[tc.doc], tc.path, got, tc.want)
		}
	}
}

func mustHash(t *testing.T, docs []Document) string {
	t.Helper()
	h, err := Hash(docs)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Redacted does not convert to a slice of documents, so its documents cannot be passed to Redact
// again. It has no field that another package can set, so only Redact and the readers of redacted
// documents can create one.
func TestRedactedIsNoSliceOfDocuments(t *testing.T) {
	r := reflect.TypeFor[Redacted]()
	for _, raw := range []reflect.Type{reflect.TypeFor[[]Document](), reflect.TypeFor[Documents]()} {
		if r.ConvertibleTo(raw) || r.AssignableTo(raw) || raw.ConvertibleTo(r) {
			t.Errorf("Redacted converts to or from %s", raw)
		}
	}
	for f := range r.Fields() {
		if f.IsExported() {
			t.Errorf("Redacted has the exported field %s", f.Name)
		}
	}
}

// Redacted documents read back by RedactedObjects or ParseRedacted equal those Redact returned.
// Reading does not hide anything again, so their hashes and Secret values still match the original
// documents.
func TestRedactedReadBack(t *testing.T) {
	docs := parseDocs(t, withSecrets)
	want := Redact(docs)
	text, err := Encode(want.Documents())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRedacted(strings.NewReader(text.Text))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Redacted{"RedactedObjects": RedactedObjects(want.Objects()), "ParseRedacted": parsed} {
		if !reflect.DeepEqual(got.Objects(), want.Objects()) {
			t.Errorf("%s: %v, want %v", name, got.Objects(), want.Objects())
		}
		h, err := got.hash()
		if err != nil || h != mustHash(t, docs) {
			t.Errorf("%s: hash %s, %v; want Hash of the documents %s", name, h, err, mustHash(t, docs))
		}
	}
}

// Hash is the hash of the documents Redact returns. It therefore hides every value Redact hides,
// including those of an embedded Secret object.
func TestHashIsOfRedact(t *testing.T) {
	docs := parseDocs(t, withSecrets)
	rotated := parseDocs(t, strings.Replace(withSecrets, "stringData: {p: plain}", "stringData: {p: other}", 1))
	if want, err := Redact(docs).hash(); err != nil || mustHash(t, docs) != want {
		t.Errorf("Hash %s, want %s: %v", mustHash(t, docs), want, err)
	}
	if mustHash(t, docs) == mustHash(t, rotated) {
		t.Error("an embedded Secret object's rotated value hashes alike")
	}
}

// CheckRedacted accepts a set without a SystemDisk, fills in its defaults and keeps it redacted.
// Like Translate, it refuses an unknown kind, a reference that does not resolve, and a Mirror that
// RegistriesOf refuses.
func TestCheckRedacted(t *testing.T) {
	got, err := CheckRedacted(Redact(parseDocs(t, registriesDocs)), schemas(t), Target{})
	if err != nil {
		t.Fatalf("CheckRedacted = %v", err)
	}
	text, err := json.Marshal(got.Objects())
	if err != nil {
		t.Fatal(err)
	}
	if got.Len() != 4 || !strings.Contains(string(text), `"token":"`+sum("s3cret")+`"`) || strings.Contains(string(text), `"s3cret"`) {
		t.Errorf("CheckRedacted = %s, want the four documents with the Secret's value hidden", text)
	}
	// Apart from the SystemDisk, the documents are the same as those from translating the set with
	// a SystemDisk.
	translated, _, err := TranslateRedacted("n1", Redact(parseDocs(t, minimal+"---\n"+registriesDocs)), schemas(t), Target{Platform: "metal"})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(translated.Objects(), func(o map[string]any) bool { return o["kind"] == "SystemDisk" })
	if !reflect.DeepEqual(got.Objects(), want) {
		t.Errorf("CheckRedacted = %v, want the documents TranslateRedacted gives, %v", got.Objects(), want)
	}
	for name, tc := range map[string]struct{ docs, want string }{
		"an unknown kind":                   {strings.Replace(registriesDocs, "kind: Mirror", "kind: Mirorr", 1), `does not accept kind "Mirorr"`},
		"a reference that does not resolve": {strings.Replace(registriesDocs, "name: hub, key: token", "name: lab, key: token", 1), `"lab"`},
		"a plain HTTP endpoint":             {strings.Replace(registriesDocs, "insecure: true", "insecure: false", 1), "is plain HTTP"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := CheckRedacted(Redact(parseDocs(t, tc.docs)), schemas(t), Target{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Redact replaces a Secret value that is not a string with an empty value of the same JSON type, so
// a schema that expects strings refuses it like the original. Hash uses the redacted form, so two
// such values have the same hash. That is harmless, because no schema accepts either and neither is
// ever delivered.
func TestRedactKeepsTheTypeOfOtherValues(t *testing.T) {
	for value, want := range map[string]string{
		"12345":  `0`,
		"1.5":    `0`,
		"true":   `false`,
		"[a, b]": `[]`,
		"{a: b}": `{}`,
		"null":   `null`,
	} {
		docs := parseDocs(t, strings.Replace(withSecrets, "token: s3cret", "token: "+value, 1))
		data, err := json.Marshal(Redact(docs).docs[0].Object["spec"])
		if err != nil {
			t.Fatal(err)
		}
		if got := string(data); got != `{"data":{"token":`+want+`}}` {
			t.Errorf("%s redacts to %s, want the token %s", value, got, want)
		}
	}
	a := parseDocs(t, strings.Replace(withSecrets, "token: s3cret", "token: 1", 1))
	b := parseDocs(t, strings.Replace(withSecrets, "token: s3cret", "token: 2", 1))
	if mustHash(t, a) != mustHash(t, b) {
		t.Error("two numbers hash apart")
	}
	// A number created in Go is hidden like a parsed one.
	for _, v := range []any{1.5, 7, int64(7)} {
		got := hideValue(v)
		if got != json.Number("0") {
			t.Errorf("%#v hides as %#v, want 0", v, got)
		}
	}
}

// A Secret whose spec or spec.data is not an object is never accepted by a schema, but its value
// must still not reach a checker. Redact replaces it as a whole with its type's zero value, or with
// the hash of a string.
func TestRedactHidesDataThatIsNoObject(t *testing.T) {
	for in, want := range map[string]string{
		"spec: {data: s3cret}":   `{"data":"` + sum("s3cret") + `"}`,
		"spec: {data: [s3cret]}": `{"data":[]}`,
		"spec: {data: 12345}":    `{"data":0}`,
		"spec: s3cret":           `"` + sum("s3cret") + `"`,
		"spec: [s3cret]":         `[]`,
	} {
		docs := parseDocs(t, "apiVersion: chalkos.dev/v1alpha1\nkind: Secret\nmetadata: {name: s}\n"+in+"\n")
		data, err := json.Marshal(Redact(docs).docs[0].Object["spec"])
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("%s redacts to %s, want %s", in, data, want)
		}
	}
}
