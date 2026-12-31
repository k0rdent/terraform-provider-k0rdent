package provider

import (
	"testing"
	"time"
)

func TestFreedRetry_CanFit(t *testing.T) {
	here := clusterTarget{region: "r1", project: "p1"}
	refusal := func(scope string, requested, limit, used int64) (q quotaRefusal) {
		q = quotaRefusal{Dimension: quotaNodes, Requested: requested, Admissible: max(0, limit-used), BindingScope: scope}
		q.Scopes = append(q.Scopes, struct {
			Scope    string `json:"scope"`
			TargetID string `json:"targetId"`
			Limit    int64  `json:"limit"`
			Used     int64  `json:"used"`
			Headroom int64  `json:"headroom"`
		}{Scope: scope, Limit: limit, Used: used, Headroom: max(0, limit-used)})
		return q
	}
	freed := func(project, dimension string, n int64) []freedCapacity {
		return []freedCapacity{{region: "r1", project: project, amounts: map[string]int64{dimension: n}}}
	}
	unscoped := refusal("project", 2, 4, 4)
	unscoped.Scopes = nil
	for _, tc := range []struct {
		name   string
		q      quotaRefusal
		recent []freedCapacity
		want   bool
	}{
		{"the delete makes exactly enough room", refusal("project", 2, 4, 4), freed("p1", quotaNodes, 2), true},
		{"one short", refusal("project", 3, 4, 4), freed("p1", quotaNodes, 2), false},
		{"above the limit", refusal("project", 5, 4, 4), freed("p1", quotaNodes, 9), false},
		{"another project's delete frees no project quota", refusal("project", 2, 4, 4), freed("p2", quotaNodes, 2), false},
		{"another project's delete frees organization quota", refusal("tenant", 2, 4, 4), freed("p2", quotaNodes, 2), true},
		{"another dimension", refusal("project", 2, 4, 4), freed("p1", quotaStorage, 2), false},
		{"no delete", refusal("project", 2, 4, 4), nil, false},
		{"no scopes, enough", unscoped, freed("p1", quotaNodes, 2), true},
		{"no scopes, short", unscoped, freed("p1", quotaNodes, 1), false},
	} {
		if got := (&freedRetry{target: here}).canFit(tc.q, tc.recent); got != tc.want {
			t.Errorf("%s: canFit = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestFreedLedger_ForgetsAnOldDelete(t *testing.T) {
	var l freedLedger
	l.add(freedCapacity{kind: nameCluster})
	if len(l.recent()) != 1 {
		t.Fatal("a delete that just finished isn't recent")
	}
	l.freed[0].at = time.Now().Add(-freedWindow)
	if len(l.recent()) != 0 {
		t.Error("a delete older than the window still counts")
	}
}
