package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
)

// allSchemas returns the fixture schemas of the built-in kinds together with the networkd fixture.
func allSchemas(t *testing.T) *schema.Schemas {
	t.Helper()
	return schematest.Load(t, schematest.Builtin, schematest.Networkd)
}

func TestIdentityCarriesTheMatchedMAC(t *testing.T) {
	s, err := NewSet(mustParse(t, minimal+`---
apiVersion: networkd.chalkos.dev/v1alpha1
kind: Network
metadata: {name: 10-lab}
spec:
  match: {macAddress: "52:54:00:7b:00:11"}
  network: {address: [10.0.0.11/24]}
`), allSchemas(t))
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Identity("n1", "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"networks": map[string]any{"10-lab": map[string]any{
		"address":     []any{"10.0.0.11/24"},
		"matchConfig": map[string]any{"MACAddress": "52:54:00:7b:00:11"},
	}}}
	if !reflect.DeepEqual(id.Network, want) {
		t.Errorf("network = %#v, want %#v", id.Network, want)
	}
}

func mustParse(t *testing.T, yaml string) []Document {
	t.Helper()
	docs, err := Parse(strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// The identity contains the image's platform but no role. The image's schemas decide which config a
// node accepts, not a role.
func TestIdentityNamesNoRole(t *testing.T) {
	s, err := NewSet(mustParse(t, minimal), allSchemas(t))
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Identity("n1", "kvm")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"role"`) || id.Platform != "kvm" {
		t.Errorf("identity = %s, want the platform kvm and no role", data)
	}
}

// TestSwapVolume checks that the core translation accepts a swap volume.
func TestSwapVolume(t *testing.T) {
	s, err := parseSet(t, minimal+
		"---\napiVersion: storage.chalkos.dev/v1alpha1\nkind: Volume\nmetadata: {name: swap}\nspec: {size: 4G, format: swap}\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Identity("n1", ""); err != nil {
		t.Fatal(err)
	}
}

// hostDoc returns a Host document. hostname is YAML.
func hostDoc(hostname string) string {
	return "---\napiVersion: chalkos.dev/v1alpha1\nkind: Host\nmetadata: {name: default}\nspec: {hostname: " + hostname + "}\n"
}

// TestIdentityHostname checks that the hostname comes from the Host document. If there is none, or
// its hostname is null, it is the node's name.
func TestIdentityHostname(t *testing.T) {
	for name, tc := range map[string]struct{ docs, want string }{
		"a Host":                    {hostDoc("host1"), "host1"},
		"a Host without a hostname": {hostDoc("null"), "n1"},
		"a Host with an empty spec": {"---\napiVersion: chalkos.dev/v1alpha1\nkind: Host\nmetadata: {name: default}\nspec: {}\n", "n1"},
		"no Host":                   {"", "n1"},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := parseSet(t, minimal+tc.docs)
			if err != nil {
				t.Fatal(err)
			}
			id, err := s.Identity("n1", "")
			if err != nil {
				t.Fatal(err)
			}
			if id.Hostname != tc.want {
				t.Errorf("hostname = %q, want %q", id.Hostname, tc.want)
			}
		})
	}
}

// The container platform does not run udev, which applies Link documents. Translation and the check
// used by image tests refuse them there, before the schemas are checked. On other platforms they
// are accepted.
func TestTranslateRefusesLinksOnTheContainerPlatform(t *testing.T) {
	docs := mustParse(t, minimal+"---\napiVersion: networkd.chalkos.dev/v1alpha1\nkind: Link\nmetadata: {name: 10-uplink}\nspec: {}\n")
	_, _, err := Translate("n1", docs, allSchemas(t), Target{Platform: constants.ContainerPlatform})
	if err == nil || !strings.Contains(err.Error(), "Link/10-uplink: Link documents are unsupported on the container platform") {
		t.Errorf("Translate on the container platform = %v", err)
	}
	if _, _, err := Translate("n1", mustParse(t, minimal), allSchemas(t), Target{Platform: constants.ContainerPlatform}); err != nil {
		t.Errorf("a config without Link documents: %v", err)
	}
	// Image tests check the set the same way as chalkd.
	if _, err := CheckRedacted(Redact(docs), allSchemas(t), Target{Platform: constants.ContainerPlatform}); err == nil || !strings.Contains(err.Error(), "Link documents are unsupported") {
		t.Errorf("CheckRedacted on the container platform = %v", err)
	}
}
