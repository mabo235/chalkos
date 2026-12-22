package materials_test

import (
	"slices"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/clustersecrets/secretstest"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	sdkmaterials "github.com/chalkos-dev/chalkos/pkg/sdk/materials"
	"github.com/chalkos-dev/chalkos/pkg/sdk/simnode"
)

// Without a flavor that declares roles, For uses the roles of the image's descriptor. A coordinator
// gets the coordinators' share, and the other nodes get the rest.
func TestForCutsByTheDescriptorsRoles(t *testing.T) {
	table := simnode.Table(t, secretstest.Flavor)
	b, err := orchestration.Load([]byte(`{"apiVersion": "orchestration.chalkos.dev/v1alpha1", "flavor": "chalktest",
		"roles": {"coordinator": "node.name.startsWith('cp')", "storage": "node.name == 'w1'"}}`), table)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := orchestration.Compile(b)
	if err != nil {
		t.Fatal(err)
	}
	if r := sdkmaterials.DescriptorRole(comp, "cp1", nil); !r.Coordinator || !slices.Equal(r.Names, []string{"coordinator"}) {
		t.Errorf("cp1's role = %+v", r)
	}
	if r := sdkmaterials.DescriptorRole(comp, "w1", nil); r.Coordinator || !slices.Equal(r.Names, []string{"storage"}) {
		t.Errorf("w1's role = %+v", r)
	}
	now := time.Now()
	s := secretstest.Cluster(t, "lab", now)
	for node, want := range map[string][]string{
		"cp1": {"ca", "encryptionKey", "nodeIssuer", "proxyCA", "servingCA", "storeCA", "tokenKey"},
		"w1":  {"ca", "client", "servingCA"},
	} {
		got, err := sdkmaterials.For(nil, comp, s, secretstest.Declarations(), node, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names(got), want) {
			t.Errorf("For %s = %q, want %q", node, names(got), want)
		}
	}
}

// A node without materials is current for a cut that gives it none, for example after an
// installation with an image that declares no materials. It is not current for a cut that gives it
// some.
func TestCurrentWithoutMaterials(t *testing.T) {
	empty := &nodev1.Materials{Cluster: "lab"}
	if !sdkmaterials.Current(nil, empty, nil, time.Now()) {
		t.Error("a node without materials does not hold an empty cut")
	}
	if sdkmaterials.Current(nil, &nodev1.Materials{Cluster: "lab", Materials: []*nodev1.Material{{Name: "ca", Type: "x509-ca"}}}, nil, time.Now()) {
		t.Error("a node without materials holds a cut that gives it some")
	}
	if sdkmaterials.Current(&nodev1.MaterialsStatus{Cluster: "other"}, empty, nil, time.Now()) {
		t.Error("a node that holds another cluster's materials holds an empty cut")
	}
}

// A leaf is due at renewBefore before its expiry or, without renewBefore, after two thirds of its
// lifetime. An expired leaf is due too. A leaf whose CA caps its expiry is not due while a new leaf
// would expire no later. Held only checks that the leaf is present.
func TestCurrentRenewsDueLeaves(t *testing.T) {
	const day = 24 * time.Hour
	issued := time.Now()
	s := secretstest.Cluster(t, "lab", issued)
	w1 := sdkmaterials.Node{Name: "w1"}
	for _, c := range []struct {
		name                  string
		lifetime, renewBefore string
		after                 time.Duration
		current               bool
	}{
		{"fresh", "1y", "", 30 * day, true},
		{"due after two thirds", "1y", "", 250 * day, false},
		{"expired", "1y", "", 400 * day, false},
		{"before renewBefore", "1y", "200d", 150 * day, true},
		{"within renewBefore", "1y", "200d", 170 * day, false},
		{"capped by its CA", "30y", "", 8 * 365 * day, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := secretstest.Declarations()
			leaf := d.Leaves["client"]
			leaf.Lifetime, leaf.RenewBefore = c.lifetime, c.renewBefore
			d.Leaves["client"] = leaf
			held, err := sdkmaterials.Cut(s, d, w1, issued)
			if err != nil {
				t.Fatal(err)
			}
			index, err := materials.IndexOf(held)
			if err != nil {
				t.Fatal(err)
			}
			now := issued.Add(c.after)
			cut, err := sdkmaterials.Cut(s, d, w1, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := sdkmaterials.Current(index.Status(), cut, d, now); got != c.current {
				t.Errorf("Current %s after issue = %v, want %v", c.after, got, c.current)
			}
			if !sdkmaterials.Held(index.Status(), cut) {
				t.Errorf("Held %s after issue = false", c.after)
			}
		})
	}
}
