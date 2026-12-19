package provider

import "testing"

// Terraform gives no address with a plan, so the counts decide whether a
// create of a held ID replaces a tainted row or comes from a second address.
func TestHeldPlansTellAReplacementFromASecondAddress(t *testing.T) {
	t.Parallel()
	const read, keep, create = "read", "keep", "create"
	for _, tc := range []struct {
		name   string
		steps  []string
		second bool
	}{
		{"tainted row", []string{read, create}, false},
		{"kept row", []string{read, keep}, false},
		{"kept row without a refresh", []string{keep}, false},
		{"tainted row beside a deposed copy", []string{read, read, keep, create}, false},
		{"second address after the kept row", []string{read, keep, create}, true},
		{"second address before the kept row", []string{read, create, keep}, true},
		{"second address beside a tainted row", []string{read, create, create}, true},
		{"second address without a refresh", []string{keep, create}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var plans heldPlans
			second := false
			for _, step := range tc.steps {
				switch step {
				case read:
					plans.read("tf-1")
				case keep:
					second = plans.keep("tf-1")
				case create:
					second = plans.create("tf-1")
				}
			}
			if second != tc.second {
				t.Errorf("%v reports a second address: %t, want %t", tc.steps, second, tc.second)
			}
			if plans.keep("tf-2") {
				t.Error("one ID's plans counted against another")
			}
		})
	}
}
