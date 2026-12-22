package deliver_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
	"github.com/chalkos-dev/chalkos/pkg/schema/schematest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver"
	"github.com/chalkos-dev/chalkos/pkg/sdk/deliver/delivertest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/sdktest"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// TestClusterDeclarationsOfAnUnflavoredImage proves that an unflavored image without secrets.json
// declares nothing.
func TestClusterDeclarationsOfAnUnflavoredImage(t *testing.T) {
	fc := delivertest.Load(t, delivertest.Lab(t, "n1"))
	cd, unread, err := deliver.ClusterDeclarations(fc, false)
	if err != nil || unread != nil {
		t.Fatalf("ClusterDeclarations = %+v, %v", unread, err)
	}
	if cd == nil || cd.Flavor != "" || len(cd.Materials) != 0 {
		t.Errorf("declarations = %+v", cd)
	}
}

// TestClusterDeclarationsOfAnImageNotBuilt proves that an image whose directory does not exist yet
// is returned as unread, without an error.
func TestClusterDeclarationsOfAnImageNotBuilt(t *testing.T) {
	path := delivertest.Lab(t, "n1")
	if err := os.RemoveAll(filepath.Join(filepath.Dir(path), "images", "test-metal")); err != nil {
		t.Fatal(err)
	}
	fc := delivertest.Load(t, path)
	cd, unread, err := deliver.ClusterDeclarations(fc, false)
	if err != nil {
		t.Fatal(err)
	}
	if unread == nil || unread.Cluster != "lab" || unread.Image != "test-metal" || unread.Err != nil || cd != nil {
		t.Errorf("unread = %+v, declarations = %+v", unread, cd)
	}
}

// TestClusterDeclarationsOfAnUnreadableRegistry proves that an image in a registry that does not
// answer is returned as unread when lenient, and is an error otherwise.
func TestClusterDeclarationsOfAnUnreadableRegistry(t *testing.T) {
	path := delivertest.Lab(t, "n1")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(data), "{directory: images/test-metal}", `{oci: "127.0.0.1:1/lab/test-metal:v1"}`, 1)
	delivertest.WriteFile(t, path, text)
	fc := delivertest.Load(t, path)
	_, unread, err := deliver.ClusterDeclarations(fc, true)
	if err != nil || unread == nil || unread.Image != "test-metal" || unread.Err == nil {
		t.Fatalf("lenient: unread = %+v, err = %v", unread, err)
	}
	if _, _, err := deliver.ClusterDeclarations(fc, false); err == nil || !strings.Contains(err.Error(), "MachinePool lab: the image test-metal") {
		t.Errorf("strict: err = %v", err)
	}
}

// mixedLab returns the cluster lab of the flavor acmedb with the x86-64 node n1 and the arm64 node n2.
// Its image is an index in a registry, with the given contract for each architecture.
func mixedLab(t *testing.T, contracts map[string]ociimage.Contract) *fleet.Cluster {
	t.Helper()
	ref := ocitest.Registry(t) + "/lab/test-metal:v1"
	var images []string
	for a, c := range contracts {
		h := ocitest.Header()
		h.Architecture = a
		c.Metadata = []byte(strings.Replace(string(ocitest.Metadata("test-metal", h)), "{", `{"flavor": "acmedb", `, 1))
		c.Schemas = schematest.Files(t, sdktest.Schemas...)
		c.Definitions = ocitest.Contract().Definitions
		images = append(images, ocitest.Push(t, ocitest.Image(t, h, c), ref+"-"+a))
	}
	if _, err := ociimage.PushIndex(t.Context(), ref, images, ocitest.Source(t, ref)); err != nil {
		t.Fatal(err)
	}
	path := delivertest.Lab(t, "n1", "n2")
	useRegistry(t, path, ref)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	delivertest.WriteFile(t, path, strings.NewReplacer("spec:\n  images:", "spec:\n  flavor: acmedb\n  images:", "n2: {", "n2: {architecture: arm64, ").Replace(string(data)))
	return delivertest.Load(t, path)
}

// TestClusterDeclarationsOfTwoArchitectures reads the image of each architecture that the machines
// of a pool have, and refuses images that declare different materials.
func TestClusterDeclarationsOfTwoArchitectures(t *testing.T) {
	declarations := func(names ...string) []byte {
		var ms []string
		for _, n := range names {
			ms = append(ms, `"`+n+`": {"type": "random", "bytes": 32}`)
		}
		return []byte(`{"apiVersion": "secrets.chalkos.dev/v1alpha1", "flavor": "acmedb", "materials": {` + strings.Join(ms, ", ") + `}}`)
	}
	for name, tc := range map[string]struct {
		arm64   []byte
		refused bool
	}{
		"same":      {declarations("token"), false},
		"different": {declarations("token", "extra"), true},
	} {
		t.Run(name, func(t *testing.T) {
			fc := mixedLab(t, map[string]ociimage.Contract{"x86-64": {Secrets: declarations("token")}, "arm64": {Secrets: tc.arm64}})
			d, unread, err := deliver.ClusterDeclarations(fc, false)
			switch {
			case tc.refused:
				if err == nil || !strings.Contains(err.Error(), "declare different materials: lab test-metal (arm64) sha256:") || !strings.Contains(err.Error(), ", lab test-metal (x86-64) sha256:") {
					t.Errorf("err = %v", err)
				}
			case err != nil || unread != nil || len(d.Materials) != 1:
				t.Errorf("ClusterDeclarations = %+v, %+v, %v", d, unread, err)
			}
		})
	}
}

// TestBundleOfTwoArchitectures accepts hook tables that only differ in their programs between the
// architectures, and refuses any other difference.
func TestBundleOfTwoArchitectures(t *testing.T) {
	probe := hook.Read("probe", func(context.Context, hook.Call, hook.None) hook.Result[hook.None] {
		return hook.OK(hook.None{}, "")
	})
	x86 := simnode.Table(t, "acmedb", probe)
	arm64 := bytes.ReplaceAll(x86, []byte("/nix/store/aaaa-"), []byte("/nix/store/bbbb-"))
	for name, tc := range map[string]struct {
		arm64   []byte
		refused bool
	}{
		"programs": {arm64, false},
		"roles":    {bytes.ReplaceAll(arm64, []byte(`"role":"reader"`), []byte(`"role":"operator"`)), true},
	} {
		t.Run(name, func(t *testing.T) {
			fc := mixedLab(t, map[string]ociimage.Contract{"x86-64": {Hooks: x86}, "arm64": {Hooks: tc.arm64}})
			b, err := deliver.NewCluster(fc, nil, nil).Bundle()
			switch {
			case tc.refused:
				if err == nil || !strings.Contains(err.Error(), "the images of n1 and n2 carry different orchestration descriptors") {
					t.Errorf("err = %v", err)
				}
			case err != nil || b == nil || b.Hooks == nil:
				t.Errorf("Bundle = %+v, %v", b, err)
			}
		})
	}
}
