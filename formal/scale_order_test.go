package formal

import (
	"cmp"
	"slices"
)

// A seed picks an index into an ordered list of paths. TLC fingerprints can
// change when an unrelated scenario adds a field. Preserve the original
// family and branch order so a seed keeps exercising the same failures.
func orderScaleReplay(m machine) {
	families := []string{
		"cluster-mixed-grow", "cluster-mixed-guard", "group-drop-and-grow",
		"group-from-zero-refused", "group-add-replacement", "group-add-and-grow",
		"group-missing-pool", "group-mixed-replacement", "cluster-to-zero",
	}
	rank := func(id string) int { return slices.Index(families, familyOf("scale", m.states[id])) }
	slices.SortFunc(m.initial, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
	for id, links := range m.edges {
		slices.SortStableFunc(links, func(a, b step) int {
			if a.action != b.action {
				return cmp.Compare(a.action, b.action)
			}
			diff := cmp.Compare(number(m.states[a.node], "remote", "admissions"), number(m.states[b.node], "remote", "admissions"))
			if admissionFirst(m.states[id], a.action) {
				return -diff
			}
			return diff
		})
	}
}

// The replay graph has two possible outcomes for a lost answer and a
// late delivery. This records which outcome came first in the original draw.
func admissionFirst(source state, action string) bool {
	family := familyOf("scale", source)
	phase, intent := text(source, "phase"), text(source, "intent")
	if action == "LoseAnswer" {
		return intent == "create" || family == "cluster-to-zero"
	}
	if intent == "create" {
		return phase != "plan"
	}
	switch phase {
	case "stopped":
		return intent == "delete" || family == "cluster-to-zero"
	case "plan":
		return family != "group-drop-and-grow" && family != "group-add-and-grow"
	case "send":
		return family != "group-add-replacement" && family != "cluster-to-zero"
	default:
		return family != "cluster-to-zero"
	}
}
