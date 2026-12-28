package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	uidA = "aaaaaaaa-0000-4000-8000-000000000001"
	uidB = "bbbbbbbb-0000-4000-8000-000000000002"
)

func listedCluster(uid, state string, counts ...int) string {
	var pools []string
	for i, n := range counts {
		pools = append(pools, fmt.Sprintf(`{"id":"p%d","nodeCount":%d}`, i, n))
	}
	return fmt.Sprintf(`{"id":"c","uid":%q,"state":%q,"nodePools":[%s],"tags":{},"securityGroups":[]}`, uid, state, strings.Join(pools, ","))
}

func clusterPage(offset, total int, clusters ...string) string {
	return fmt.Sprintf(`{"clusters":[%s],"offset":%d,"totalCount":%d}`, strings.Join(clusters, ","), offset, total)
}

func TestProjectUsageReading(t *testing.T) {
	const tenant = `{"scope":"tenant","targetId":"org-a","limit":9,"used":5,"headroom":4}`
	const project = `{"scope":"project","targetId":"project-a","limit":3,"used":2,"headroom":1}`
	quota := func(enforced bool, headroom int, scopes ...string) string {
		return fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","enforced":%t,"overLimit":false,"headroom":%d,"scopes":[%s]}]}`, enforced, headroom, strings.Join(scopes, ","))
	}
	a, b := listedCluster(uidA, "active", 1, 1), listedCluster(uidB, "creating", 1)
	usual := quota(true, 1, tenant, project)
	for name, tc := range map[string]struct {
		quota  string
		pages  []string // in the order they're asked for, the last one repeats
		used   int64    // -1 if it isn't known
		nodes  map[string]int64
		fails  string
		shared bool
	}{
		"the project's own count": {quota: usual, pages: []string{clusterPage(0, 2, a, b)}, used: 2, nodes: map[string]int64{uidA: 2, uidB: 1}},
		"no quota of its own":     {quota: quota(true, 4, tenant), pages: []string{clusterPage(0, 0)}, used: 5, shared: true},
		"another project's share": {quota: bothQuotasView(8, 7, 3, 1), pages: []string{clusterPage(0, 1, b)}, used: 2, shared: true, nodes: map[string]int64{uidB: 1}},
		"the organization alone":  {quota: organizationQuotaView(3, 3), pages: []string{clusterPage(0, 0)}, used: 3, shared: true},
		"not enforced": {quota: `{"dimensions":[{"dimension":"node_count","enforced":false,"overLimit":false,"scopes":[{"scope":"tenant","targetId":"org-a"}]}]}`,
			pages: []string{clusterPage(0, 1, a)}, fails: "nor its organization has an enforced node quota"},
		"no reported usage": {quota: quota(true, 1, tenant, `{"scope":"project","targetId":"project-a","limit":3,"headroom":1}`),
			pages: []string{clusterPage(0, 1, a)}, used: -1, nodes: map[string]int64{uidA: 2}},
		"two pages": {quota: usual, pages: []string{clusterPage(0, 2, a), clusterPage(1, 2, b), clusterPage(0, 2, a), clusterPage(1, 2, b)},
			used: 2, nodes: map[string]int64{uidA: 2, uidB: 1}},
		"one goes away in between": {quota: usual, pages: []string{clusterPage(0, 2, a, b), clusterPage(0, 1, b)}, used: 2, nodes: map[string]int64{uidB: 1}},
		"failed, deleted and deleting": {quota: usual, pages: []string{clusterPage(0, 3, listedCluster(uidA, "failed", 2),
			listedCluster(uidB, "deleting"), listedCluster("cccccccc-0000-4000-8000-000000000003", "deleted", 1))}, used: 2, nodes: map[string]int64{uidA: 0, uidB: 1}},
		"a repeated cluster": {quota: usual, pages: []string{clusterPage(0, 2, a, a)}, fails: "listed twice"},
		"no UID":             {quota: usual, pages: []string{clusterPage(0, 1, `{"id":"c","state":"active","nodePools":[],"tags":{},"securityGroups":[]}`)}, fails: "no UID"},
		"an incomplete list": {quota: usual, pages: []string{clusterPage(0, 2, a), clusterPage(1, 2)}, fails: "incomplete"},
		"the wrong page":     {quota: usual, pages: []string{clusterPage(7, 2, a)}, fails: "unexpected page"},
		"no total":           {quota: usual, pages: []string{`{"clusters":[]}`}, fails: "unexpected page"},
		"not a quota":        {quota: `{}`, pages: []string{clusterPage(0, 0)}, fails: "quota"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("REAL_API_KUBE_CONTEXT", "")
			var asked atomic.Int32
			d := usageDriver(t, tc.quota, func(w http.ResponseWriter) {
				_, _ = fmt.Fprint(w, tc.pages[min(int(asked.Add(1)), len(tc.pages))-1])
			})
			u, err := d.usage(t.Context())
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("returned %v, want an error about %q", err, tc.fails)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if known := u.used != nil; known != (tc.used >= 0) || known && *u.used != tc.used {
				t.Errorf("used %v, want %d", u.used, tc.used)
			}
			if u.shared != tc.shared {
				t.Errorf("shared with other projects = %t, want %t", u.shared, tc.shared)
			}
			if len(u.clusters) != len(tc.nodes) {
				t.Errorf("clusters %v, want %v", u.clusters, tc.nodes)
			}
			for _, c := range u.clusters {
				if want, ok := tc.nodes[c.uid]; !ok || want != c.nodes {
					t.Errorf("cluster %s has %d nodes, want %d", c.uid, c.nodes, want)
				}
			}
		})
	}
}

// usageDriver talks to an API with this quota and these cluster pages.
func usageDriver(t *testing.T, quota string, page func(http.ResponseWriter)) *hardwareReleaseDriver {
	t.Helper()
	tokens := hardwareQuotaViewHTTP(t, quota)
	return hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == platformClusterList {
			page(w)
			return
		}
		tokens.ServeHTTP(w, r)
	}), 0, platformEmptyShareTypePage)
}
