package cluster

import (
	"maps"
	"slices"
)

// SplitScaleTargets compares desired pool sizes with settled ones and builds a
// target for each change, ordered by pool ID. A pool that keeps its size
// produces no target, and a pool missing from settled counts as an increase.
func SplitScaleTargets[Count int | int64, Target any](desired, settled map[string]Count,
	target func(string, Count) Target,
) (increases, decreases []Target) {
	for _, id := range slices.Sorted(maps.Keys(desired)) {
		count := desired[id]
		current, known := settled[id]
		switch {
		case known && count == current:
			continue
		case known && count < current:
			decreases = append(decreases, target(id, count))
		default:
			increases = append(increases, target(id, count))
		}
	}
	return increases, decreases
}
