package engine

import "slices"

// waveInputs are what a run's waves are made of.
type waveInputs struct {
	kind Kind
	// named are the nodes the run was asked for, in the order named; maxUnavailable how many of
	// the others a wave of an upgrade or a reboot takes.
	named          []string
	maxUnavailable int
	// descriptorWaves are the waves of the flavors with a descriptor, as their order makes them.
	descriptorWaves [][]string
	// rest are the other nodes, sorted; first those of them that go first, one at a time.
	rest  []string
	first map[string]bool
	// ordered is set for a delivery its constraints order.
	ordered bool
}

// planWaves makes a run's waves: those of the flavors with a descriptor first; then each other
// node that goes first alone, then the rest in batches of maxUnavailable; a delivery's other
// nodes one at a time, in the order named unless the delivery is ordered.
func planWaves(w waveInputs) [][]string {
	waves := slices.Clone(w.descriptorWaves)
	var first, others []string
	for _, name := range w.rest {
		if w.first[name] {
			first = append(first, name)
		} else {
			others = append(others, name)
		}
	}
	if w.kind == KindDeliver {
		order := slices.Concat(first, others)
		if !w.ordered {
			order = slices.DeleteFunc(slices.Clone(w.named), func(name string) bool { return !slices.Contains(w.rest, name) })
		}
		for _, name := range order {
			waves = append(waves, []string{name})
		}
		return waves
	}
	for _, name := range first {
		waves = append(waves, []string{name})
	}
	for batch := range slices.Chunk(others, max(w.maxUnavailable, 1)) {
		waves = append(waves, batch)
	}
	return waves
}
