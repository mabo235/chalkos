package engine

import "testing"

// TestPlanWaves covers the waves of an upgrade, a reboot and a delivery, ordered or not, with and
// without a descriptor's waves.
func TestPlanWaves(t *testing.T) {
	rest := []string{"cp1", "cp2", "w1", "w2", "w3"}
	coordinators := map[string]bool{"cp1": true, "cp2": true}
	described := [][]string{{"db-1"}, {"db-2", "db-3"}}
	for _, c := range []struct {
		name string
		w    waveInputs
		want [][]string
	}{
		{"upgrade", waveInputs{kind: KindUpgrade, rest: rest, first: coordinators, maxUnavailable: 2},
			[][]string{{"cp1"}, {"cp2"}, {"w1", "w2"}, {"w3"}}},
		{"reboot, maxUnavailable 0", waveInputs{kind: KindReboot, rest: rest, first: coordinators},
			[][]string{{"cp1"}, {"cp2"}, {"w1"}, {"w2"}, {"w3"}}},
		{"upgrade after a descriptor's waves", waveInputs{kind: KindUpgrade, rest: []string{"w1", "w2"}, maxUnavailable: 5, descriptorWaves: described},
			[][]string{{"db-1"}, {"db-2", "db-3"}, {"w1", "w2"}}},
		{"delivery in the order named", waveInputs{kind: KindDeliver, rest: rest, first: coordinators, named: []string{"w2", "cp2", "db-1", "w1"}, maxUnavailable: 2},
			[][]string{{"w2"}, {"cp2"}, {"w1"}}},
		{"ordered delivery", waveInputs{kind: KindDeliver, rest: rest, first: map[string]bool{"cp2": true}, named: []string{"w2", "cp2"}, ordered: true},
			[][]string{{"cp2"}, {"cp1"}, {"w1"}, {"w2"}, {"w3"}}},
		{"delivery after a descriptor's waves", waveInputs{kind: KindDeliver, rest: []string{"w1"}, named: []string{"w1"}, descriptorWaves: described},
			[][]string{{"db-1"}, {"db-2", "db-3"}, {"w1"}}},
	} {
		if got := planWaves(c.w); !equalWaves(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// planWaves must not change the descriptor's waves.
	w := waveInputs{kind: KindUpgrade, rest: []string{"w1"}, descriptorWaves: described}
	planWaves(w)
	if !equalWaves(described, [][]string{{"db-1"}, {"db-2", "db-3"}}) {
		t.Errorf("the descriptor's waves changed: %q", described)
	}
}
