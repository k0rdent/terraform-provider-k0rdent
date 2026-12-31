package provider

import (
	"context"
	"errors"
	"testing"
)

// TestAReplacementLeavesARecoveredObject checks the last read before the delete
// half of a replacement whose plan saw the row's own object failed.
func TestAReplacementLeavesARecoveredObject(t *testing.T) {
	t.Parallel()
	const own, other = "own-uid", "other-uid"
	for name, tc := range map[string]struct {
		healthyAtPlan bool
		held          string
		live          createLookup
		stops, fails  bool
	}{
		"active again":          {held: own, live: createLookup{found: true, uid: own, state: settledState}, stops: true},
		"changing again":        {held: own, live: createLookup{found: true, uid: own, state: "updating"}, stops: true},
		"still failed":          {held: own, live: createLookup{found: true, uid: own, state: failedState}},
		"being deleted":         {held: own, live: createLookup{found: true, uid: own, state: "deleting"}},
		"gone":                  {held: own},
		"another object's name": {held: own, live: createLookup{found: true, uid: other, state: settledState}},
		"row without a UID":     {live: createLookup{found: true, uid: own, state: settledState}},
		"healthy at the plan":   {healthyAtPlan: true, held: own, live: createLookup{found: true, uid: own, state: settledState}},
		"unreadable":            {held: own, live: createLookup{err: errors.New("no answer")}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			view := nameView{kind: nameCluster, look: func(context.Context, plannedID) createLookup { return tc.live }}
			at := plannedID{id: "c"}
			why, err := view.recovered(t.Context(), replacementMark{ID: at.id, UID: own, Failed: !tc.healthyAtPlan}, tc.held)
			if why.none() == tc.stops || (err != nil) != tc.fails {
				t.Errorf("the delete half got %+v and error %v, want a refusal: %t, an error: %t", why, err, tc.stops, tc.fails)
			}
		})
	}
}
