package rotation

import (
	"fmt"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
)

// A target rotates as the descriptor declares it, and generically if it declares nothing. If the
// images regrouped the materials since the begin, a recorded rotation continues generically, even
// though the descriptor declares its target. With unchanged materials it stays the declared one.
func TestRotatorOf(t *testing.T) {
	b := &orchestration.Bundle{Descriptor: &orchestration.Descriptor{Flavor: "db", Rotations: map[string]orchestration.Rotation{"keys": {}}}}
	keys := clustersecrets.Target{Cluster: "db", Name: "keys"}
	rot := &clustersecrets.Rotation{Target: "keys", Materials: []string{"a", "b"}}
	same := &materials.Declarations{Materials: map[string]materials.Material{"a": {Group: "keys"}, "b": {Group: "keys"}, "c": {}}}
	regrouped := &materials.Declarations{Materials: map[string]materials.Material{"a": {Group: "keys"}, "b": {Group: "other"}}}
	for name, tc := range map[string]struct {
		t    clustersecrets.Target
		d    *materials.Declarations
		rot  *clustersecrets.Rotation
		want string
	}{
		"declared":           {keys, same, nil, "rotation.descriptorRotations"},
		"declared, recorded": {keys, same, rot, "rotation.descriptorRotations"},
		"undeclared":         {clustersecrets.Target{Cluster: "db", Name: "c"}, same, nil, "rotation.materialRotations"},
		"regrouped":          {keys, regrouped, rot, "rotation.materialRotations"},
		"node issuer":        {clustersecrets.Target{Cluster: "db", Name: clustersecrets.TargetNodeIssuer}, nil, nil, "rotation.caRotations"},
	} {
		got, err := rotatorOf(b, tc.t, tc.d, tc.rot)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := fmt.Sprintf("%T", got); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
	if _, err := rotatorOf(b, clustersecrets.Target{Cluster: "db", Name: "d"}, same, nil); err == nil {
		t.Error("an undeclared material rotates")
	}
}

// unitsGranted returns nil for a node without declarations, so UnitsRestarted waits for every
// pending unit. If the declarations grant the materials to no unit, it returns an empty list.
func TestUnitsGrantedWithoutDeclarations(t *testing.T) {
	declared := &materials.Declarations{GrantTo: map[string][]string{"db.service": {"clusterToken"}}}
	r := &Run{all: []Node{{Name: "bare"}, {Name: "declared", Declarations: declared}}}
	if units, err := r.unitsGranted("bare", []string{"clusterToken"}); err != nil || units != nil {
		t.Errorf("unitsGranted(bare) = %#v, %v; want nil", units, err)
	}
	if units, err := r.unitsGranted("declared", []string{"other"}); err != nil || units == nil || len(units) != 0 {
		t.Errorf("unitsGranted(declared, other) = %#v, %v; want an empty list", units, err)
	}
	if units, err := r.unitsGranted("declared", []string{"clusterToken"}); err != nil || len(units) != 1 || units[0] != "db.service" {
		t.Errorf("unitsGranted(declared, clusterToken) = %#v, %v; want db.service", units, err)
	}
}
