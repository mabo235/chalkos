package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

const registriesDocs = `apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: hub}
spec: {host: docker.io, username: ci-bot, password: {secretRef: {name: hub, key: token}}}
---
apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: lan}
spec: {host: "10.0.0.5:5000", insecure: true}
---
apiVersion: oci.chalkos.dev/v1alpha1
kind: Mirror
metadata: {name: hub}
spec: {registry: index.docker.io, endpoints: ["https://mirror.example/cache", "http://10.0.0.5:5000"]}
---
apiVersion: chalkos.dev/v1alpha1
kind: Secret
metadata: {name: hub}
spec: {data: {token: s3cret}}
`

func parseRegistries(t *testing.T, text string) Documents {
	t.Helper()
	docs, err := Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// TestRegistriesOf checks each Registry's host, user, password and insecure flag, and each Mirror's
// endpoints. They are found under any name of their host. Without Secrets the passwords are empty.
func TestRegistriesOf(t *testing.T) {
	docs := parseRegistries(t, registriesDocs)
	got, err := RegistriesOf(docs, docs.Secrets().Lookup)
	want := Registries{
		Logins:  []RegistryCredentials{{Host: "docker.io", Username: "ci-bot", Password: "s3cret"}, {Host: "10.0.0.5:5000", Insecure: true}},
		Mirrors: []RegistryMirror{{Registry: "index.docker.io", Endpoints: []string{"https://mirror.example/cache", "http://10.0.0.5:5000"}}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("RegistriesOf = %+v, %v; want %+v", got, err, want)
	}
	if l, ok := got.Login("INDEX.docker.io"); !ok || l.Username != "ci-bot" {
		t.Errorf("Login(INDEX.docker.io) = %+v, %v", l, ok)
	}
	if _, ok := got.Login("ghcr.io"); ok {
		t.Error("Login(ghcr.io) found a Registry")
	}
	if e := got.Endpoints("docker.io"); !reflect.DeepEqual(e, want.Mirrors[0].Endpoints) {
		t.Errorf("Endpoints(docker.io) = %q", e)
	}
	if e := got.Endpoints("ghcr.io"); e != nil {
		t.Errorf("Endpoints(ghcr.io) = %q, want none", e)
	}
	bare, err := RegistriesOf(docs, nil)
	if err != nil || bare.Logins[0].Password != "" || bare.Logins[0].Username != "ci-bot" {
		t.Errorf("without Secrets: %+v, %v", bare, err)
	}
}

// TestRegistriesOfRefuses refuses two Registry or two Mirror documents for one registry under any
// of its names, an http:// endpoint whose host has no Registry that allows plain HTTP, and a
// password that is missing from the config.
func TestRegistriesOfRefuses(t *testing.T) {
	const again = "---\napiVersion: oci.chalkos.dev/v1alpha1\nkind: Mirror\nmetadata: {name: again}\nspec: {registry: %s, endpoints: [\"https://m.example\"]}\n"
	for _, tc := range []struct{ name, docs, want string }{
		{"two Registry documents of one host", registriesDocs + "---\napiVersion: oci.chalkos.dev/v1alpha1\nkind: Registry\nmetadata: {name: again}\nspec: {host: docker.io}\n",
			`Registry "hub" and Registry "again" both name the host docker.io; give one Registry document per host`},
		{"two Registry documents of one registry", registriesDocs + "---\napiVersion: oci.chalkos.dev/v1alpha1\nkind: Registry\nmetadata: {name: again}\nspec: {host: index.docker.io}\n",
			`Registry "hub" and Registry "again" name the same registry index.docker.io, as docker.io and index.docker.io; give one Registry document per host`},
		{"two Mirror documents of one registry", registriesDocs + strings.Replace(again, "%s", "index.docker.io", 1),
			`Mirror "hub" and Mirror "again" both mirror index.docker.io; give one Mirror document per registry`},
		{"two Mirror documents by two names", registriesDocs + strings.Replace(again, "%s", "Docker.io", 1),
			`Mirror "hub" and Mirror "again" mirror the same registry index.docker.io, as index.docker.io and Docker.io; give one Mirror document per registry`},
		{"a plain HTTP endpoint without insecure", strings.Replace(registriesDocs, ", insecure: true", "", 1),
			`Mirror "hub": the endpoint http://10.0.0.5:5000 is plain HTTP, which nothing authenticates; give 10.0.0.5:5000 a Registry with insecure: true to allow it`},
		{"a plain HTTP endpoint without a Registry", strings.Replace(registriesDocs, `"10.0.0.5:5000", insecure`, `"10.0.0.6:5000", insecure`, 1),
			`Mirror "hub": the endpoint http://10.0.0.5:5000 is plain HTTP, which nothing authenticates; give 10.0.0.5:5000 a Registry with insecure: true to allow it`},
		{"an endpoint with a user", strings.Replace(registriesDocs, "https://mirror.example/cache", "https://bot:s3cret@mirror.example/cache", 1),
			`Mirror "hub": the endpoint "https://bot:xxxxx@mirror.example/cache" holds a user; give the credentials of mirror.example in its Registry instead`},
		{"a missing key", strings.Replace(registriesDocs, "key: token", "key: nope", 1),
			`Registry "hub" names key "nope" of Secret "hub", which the config does not hold`},
	} {
		docs := parseRegistries(t, tc.docs)
		if _, err := RegistriesOf(docs, docs.Secrets().Lookup); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestRegistriesOfCA reads ca: cluster, a ca with PEM certificates, and clientCertificate: cluster.
func TestRegistriesOfCA(t *testing.T) {
	ca, err := pki.NewCA("lab registry CA", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	docs := parseRegistries(t, `apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: cp1}
spec: {host: "[fd00::11]:5000", ca: cluster, clientCertificate: cluster}
---
apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: lab}
spec:
  host: lab.example:5000
  ca: |
    `+strings.ReplaceAll(strings.TrimSpace(ca.Certificate), "\n", "\n    ")+"\n")
	r, err := RegistriesOf(docs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := r.Login("[fd00::11]:5000"); l.CA != CAFromCluster || !l.ClientCertificate {
		t.Errorf("cp1: %+v", l)
	}
	if l, _ := r.Login("lab.example:5000"); l.CA != strings.TrimSpace(ca.Certificate)+"\n" || l.ClientCertificate {
		t.Errorf("lab: %+v", l)
	}
}

// TestRegistriesOfRefusesABadCA refuses a ca whose PEM contains no valid certificate.
func TestRegistriesOfRefusesABadCA(t *testing.T) {
	docs := parseRegistries(t, `apiVersion: oci.chalkos.dev/v1alpha1
kind: Registry
metadata: {name: lab}
spec: {host: lab.example, ca: "-----BEGIN CERTIFICATE-----\nbm9wZQ==\n-----END CERTIFICATE-----\n"}
`)
	if _, err := RegistriesOf(docs, nil); err == nil || !strings.HasPrefix(err.Error(), `Registry "lab": ca: `) {
		t.Errorf("err = %v", err)
	}
}

// TestHostsTOML checks that each mirrored registry gets a hosts.toml with its endpoints in order,
// then the registry over HTTPS. Docker Hub's is below docker.io. Each host whose Registry allows
// plain HTTP gets one too, reached over HTTP.
func TestHostsTOML(t *testing.T) {
	r, err := RegistriesOf(parseRegistries(t, registriesDocs), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"docker.io": `server = "https://registry-1.docker.io"

[host."https://mirror.example/cache"]
  capabilities = ["pull", "resolve"]

[host."http://10.0.0.5:5000"]
  capabilities = ["pull", "resolve"]
`,
		"10.0.0.5:5000": "server = \"http://10.0.0.5:5000\"\n",
	}
	if got := r.HostsTOML(nil); !reflect.DeepEqual(got, want) {
		t.Errorf("HostsTOML = %q, want %q", got, want)
	}
}

// TestHostsTOMLFirst checks that the given endpoints come before a Mirror's, each with its CA and
// with its path as the registry API's root. A host that only they name gets a hosts.toml too. The
// upstream of an insecure Registry stays last, over plain HTTP.
func TestHostsTOMLFirst(t *testing.T) {
	r, err := RegistriesOf(parseRegistries(t, registriesDocs), nil)
	if err != nil {
		t.Fatal(err)
	}
	cluster := func(url string) HostEndpoint {
		return HostEndpoint{URL: url, OverridePath: true, CA: "/state/chalkd/ca.crt"}
	}
	first := map[string][]HostEndpoint{
		"index.docker.io": {cluster("https://[fd00::11]:5000/v2/docker.io"), cluster("https://192.0.2.12:5000/v2/docker.io")},
		"ghcr.io":         {cluster("https://[fd00::11]:5000/v2/ghcr.io")},
		"10.0.0.5:5000":   {cluster("https://[fd00::11]:5000/v2/lan")},
	}
	const fromCluster = `
[host."https://[fd00::11]:5000/v2/%s"]
  capabilities = ["pull", "resolve"]
  override_path = true
  ca = "/state/chalkd/ca.crt"
`
	want := map[string]string{
		"docker.io": `server = "https://registry-1.docker.io"
` + fmt.Sprintf(fromCluster, "docker.io") + `
[host."https://192.0.2.12:5000/v2/docker.io"]
  capabilities = ["pull", "resolve"]
  override_path = true
  ca = "/state/chalkd/ca.crt"

[host."https://mirror.example/cache"]
  capabilities = ["pull", "resolve"]

[host."http://10.0.0.5:5000"]
  capabilities = ["pull", "resolve"]
`,
		"ghcr.io":       `server = "https://ghcr.io"` + "\n" + fmt.Sprintf(fromCluster, "ghcr.io"),
		"10.0.0.5:5000": `server = "http://10.0.0.5:5000"` + "\n" + fmt.Sprintf(fromCluster, "lan"),
	}
	if got := r.HostsTOML(first); !reflect.DeepEqual(got, want) {
		t.Errorf("HostsTOML = %q, want %q", got, want)
	}
}

// TestEndpointRoot checks that a path with a v2 segment is used as the API root, and any other path
// as its prefix.
func TestEndpointRoot(t *testing.T) {
	for p, want := range map[string]struct {
		root     string
		override bool
	}{
		"":                  {"/v2", false},
		"/":                 {"/v2", false},
		"/cache":            {"/cache/v2", false},
		"/cache/":           {"/cache/v2", false},
		"/cache/v2":         {"/cache/v2", false},
		"/v2/ghcr.io":       {"/v2/ghcr.io", true},
		"/cache/v2/ghcr.io": {"/cache/v2/ghcr.io", true},
		"/v2x/ghcr.io":      {"/v2x/ghcr.io/v2", false},
	} {
		if root, override := EndpointRoot(p); root != want.root || override != want.override {
			t.Errorf("%q: %q, %v; want %q, %v", p, root, override, want.root, want.override)
		}
	}
}

// TestHostsTOMLOverridesAndDropsRepeats checks that a Mirror endpoint gets override_path if it
// names the API root, but not if it names a prefix. An endpoint that is in both first and the
// Mirror is written once, as in first.
func TestHostsTOMLOverridesAndDropsRepeats(t *testing.T) {
	r, err := RegistriesOf(parseRegistries(t, `apiVersion: oci.chalkos.dev/v1alpha1
kind: Mirror
metadata: {name: ghcr}
spec:
  registry: ghcr.io
  endpoints: ["https://[fd00::11]:5000/v2/ghcr.io", "https://[fd00::12]:5000/v2/ghcr.io", "https://mirror.lan/cache"]
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	first := map[string][]HostEndpoint{"ghcr.io": {{URL: "https://[fd00::12]:5000/v2/ghcr.io", OverridePath: true, CA: "/state/chalkd/ca.crt"}}}
	want := `server = "https://ghcr.io"

[host."https://[fd00::12]:5000/v2/ghcr.io"]
  capabilities = ["pull", "resolve"]
  override_path = true
  ca = "/state/chalkd/ca.crt"

[host."https://[fd00::11]:5000/v2/ghcr.io"]
  capabilities = ["pull", "resolve"]
  override_path = true

[host."https://mirror.lan/cache"]
  capabilities = ["pull", "resolve"]
`
	if got := r.HostsTOML(first)["ghcr.io"]; got != want {
		t.Errorf("HostsTOML = %q, want %q", got, want)
	}
}
