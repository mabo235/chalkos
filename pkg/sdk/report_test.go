package sdk_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

func TestOfflineScope(t *testing.T) {
	files := schematest.Files(t, schematest.Builtin, schematest.Networkd)
	files["fixed.example.org_v1_Net.json"] = []byte(strings.Replace(netSchema, `"enum": ["fast", "safe"]`, `"enum": ["fast", "safe"], "x-chalkos-rules":[
 {"rule":"self == oldSelf","message":"mode cannot change"},
 {"rule":"facts.enabled == true","message":"needs enabled"}]`, 1))
	c, err := sdk.SchemaContract(nil, files, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Platform = constants.ContainerPlatform
	base := parseDocuments(t, "apiVersion: storage.chalkos.dev/v1alpha1\nkind: SystemDisk\nmetadata: {name: system}\nspec: {disk: {path: /dev/null}, encryption: {mode: none, fallback: none}}\n", w1Network)
	check := func(mode string) sdk.Delivery {
		docs := append(slices.Clone(base), fixedDocs(t, [3]string{"Net", "lab", "{mode: " + mode + "}"})...)
		d, r, err := sdk.CheckWithReport(t.Context(), c, "w1", docs)
		if err != nil {
			t.Fatal(err)
		}
		for _, reason := range []string{"RUNTIME_FACTS", "PREVIOUS_CONFIG"} {
			if !slices.Contains(r.Checks, sdk.CheckResult{Check: "rule", Status: "unavailable", Kind: "Net", Path: "spec.mode", Reason: reason}) {
				t.Errorf("%+v", r)
			}
		}
		if r.SchemaDigest == "" || !slices.Contains(r.Checks, sdk.CheckResult{Check: "linkedValidators", Status: "inapplicable", Reason: "NONE_LINKED"}) {
			t.Errorf("%+v", r)
		}
		b, err := json.Marshal(r)
		if err != nil || strings.Contains(string(b), mode) || strings.Contains(string(b), "facts.enabled") {
			t.Errorf("report %s (%v)", b, err)
		}
		return d
	}
	old, next := check("safe"), check("fast")
	if err := sdk.CheckRules(c, next.Redacted, old.Redacted, "w1"); err == nil || !strings.Contains(err.Error(), "mode cannot change") {
		t.Errorf("with previous config: %v", err)
	}
}
