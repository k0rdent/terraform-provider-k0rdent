package provider

import (
	"testing"
	"time"
)

// A lost group change is claimed only from an operation that can be it.
// Resending groups to a cluster that failed for another reason would make the
// platform report it as active.
func TestUnansweredGroupsClaimOnlyTheirOwnOperation(t *testing.T) {
	t.Parallel()
	asked := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lost := unansweredGroups{UID: "u1", Before: "op1", Groups: []string{"b", "a"}, Asked: asked, Lost: asked.Add(20 * time.Minute)}
	started := clusterNow{found: true, uid: "u1", execution: "op2", state: failedState, started: asked.Add(-time.Second)}
	for name, tc := range map[string]struct {
		edit func(*clusterNow)
		live []string
		want bool
	}{
		"its own":                     {live: lost.Groups, want: true},
		"another list":                {live: []string{"a"}},
		"the operation before it":     {live: lost.Groups, edit: func(n *clusterNow) { n.execution = "op1" }},
		"no operation":                {live: lost.Groups, edit: func(n *clusterNow) { n.execution = "" }},
		"another cluster":             {live: lost.Groups, edit: func(n *clusterNow) { n.uid = "u2" }},
		"started late in the wait":    {live: lost.Groups, want: true, edit: func(n *clusterNow) { n.started = lost.Lost }},
		"an earlier operation":        {live: lost.Groups, edit: func(n *clusterNow) { n.started = asked.Add(-time.Hour) }},
		"a later operation":           {live: lost.Groups, edit: func(n *clusterNow) { n.started = asked.Add(time.Hour) }},
		"an operation without a time": {live: lost.Groups, edit: func(n *clusterNow) { n.started = time.Time{} }},
		"no cluster":                  {live: lost.Groups, edit: func(n *clusterNow) { *n = clusterNow{} }},
	} {
		now := started
		if tc.edit != nil {
			tc.edit(&now)
		}
		if got := lost.startedBy(now, tc.live); got != tc.want {
			t.Errorf("%s: startedBy = %t, want %t", name, got, tc.want)
		}
	}
}
