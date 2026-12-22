package engine

import "slices"

// waveInputs are the inputs from which a run's waves are made.
type waveInputs struct {
	kind Kind
	// named are the nodes given to the run, in that order. maxUnavailable is how many of the other
	// nodes a wave of an upgrade or a reboot takes.
	named          []string
	maxUnavailable int
	// descriptorWaves are the waves of the flavors with a descriptor, made from their order.
	descriptorWaves [][]string
	// rest are the nodes of all other flavors, sorted. first are those of them that go first, one
	// at a time.
	rest  []string
	first map[string]bool
	// ordered means that constraints decide the order of the delivery.
	ordered bool
}

// planWaves makes a run's waves. The waves of flavors with a descriptor come first. For the other
// nodes of an upgrade or a reboot, each first node has its own wave, and the rest follow in batches
// of maxUnavailable. A delivery takes the other nodes one at a time. If it is ordered, the first
// nodes go before the others, and otherwise the given order applies.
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
