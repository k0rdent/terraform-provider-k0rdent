package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// An upgrade that stops records the cluster as it read it. A pool its plan
// adds is recorded once the cluster has it. That is when a read reports the
// pool, or when a step this apply completed reached a version that lists it,
// even if a later read leaves it out. Until then state doesn't hold the pool,
// whichever way the upgrade stopped: a route that no longer gives the pool
// its sets, or a step the platform refuses. Here the route is version 1 to 2
// to 4, and version 2 adds the `system` pool.
func TestAStoppedUpgradeRecordsOnlyThePoolsTheClusterHas(t *testing.T) {
	t.Parallel()
	other := map[string]poolMetadata{"system": {labels: labelSet(map[string]string{"role": "other"})}}
	for _, tc := range []stoppedUpgradeCase{
		{name: "refused before the first step", introduced: other, bound: 1, pools: []string{"workers"}, calls: "[]"},
		{name: "the first step refused", refuse: 2, bound: 1, pools: []string{"workers"}, calls: "[upgrade 2]"},
		{name: "the second step refused", refuse: 4, bound: 2, pools: []string{"system", "workers"}, calls: "[upgrade 2 upgrade 4]"},
		{name: "the second step refused and a read leaves the pool out", refuse: 4, sparse: true, bound: 2,
			pools: []string{"system", "workers"}, calls: "[upgrade 2 upgrade 4]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t)
		})
	}
}

// stoppedUpgradeCase is one way the upgrade stops: the sets admission dropped
// for the `system` pool, or the version whose upgrade the platform refuses.
// With sparse, the cluster's reads leave the pool out after it was added.
// bound, pools and calls are what state records and what was sent.
type stoppedUpgradeCase struct {
	name       string
	introduced map[string]poolMetadata
	refuse     int
	sparse     bool
	bound      int
	pools      []string
	calls      string
}

func (tc stoppedUpgradeCase) check(t *testing.T) {
	t.Helper()
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, decorateVersion: systemPoolFrom(2, 5),
		refuse: map[int]int{tc.refuse: http.StatusUnprocessableEntity}}
	api.decorateRead = func(bound int, body map[string]any) {
		if pools, ok := body["nodePools"].([]any); ok && bound >= 2 && !tc.sparse {
			body["nodePools"] = append(pools, map[string]any{"id": "system", "nodeCount": 1})
		}
	}
	recorded, diags := stoppedUpgrade(t, api, tc.introduced)
	if !diags.HasError() {
		t.Fatal("the upgrade didn't stop")
	}
	if got := slices.Sorted(maps.Keys(recorded.NodePool.Elements())); !slices.Equal(got, tc.pools) {
		t.Errorf("state records pools %v, want %v", got, tc.pools)
	}
	if got := recorded.ClusterTypeResolved.ValueString(); got != verRef(tc.bound) {
		t.Errorf("state records the cluster at %s, want version %d", got, tc.bound)
	}
	if got := fmt.Sprint(api.calls); got != tc.calls {
		t.Errorf("calls = %s, want %s", got, tc.calls)
	}
}

// stoppedUpgrade runs the upgrade of a plan that moves api's cluster to
// version 4 and adds a one-node `system` pool, and returns what state records
// when it returns. introduced is the sets admission dropped for that pool.
func stoppedUpgrade(t *testing.T, api *upgradeAPI, introduced map[string]poolMetadata) (clusterModel, diag.Diagnostics) {
	t.Helper()
	r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute))
	stateRaw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "active"))
	planned := clusterValues(verRef(4), "", 2, "")
	planned[nameNodePool] = withValues(t, workersValue(2), map[string]tftypes.Value{"system": clusterPoolTFValue(1)})
	planRaw, _ := testValue(t, r, planned)
	var plan clusterModel
	if d := (tfsdk.Plan{Raw: planRaw, Schema: s.Schema}).Get(t.Context(), &plan); d.HasError() {
		t.Fatal(d)
	}
	// Bounded, so that a loop missing an exit fails rather than hangs.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
	h := heldTestCluster(r, identityHeld)
	recording := clusterRecording{h: h, plan: plan, state: &st, private: memPrivate{}, unadded: map[string]bool{"system": true}}
	diags := r.upgrade(clusterWriteContext(ctx, h), recording, nil, introduced)
	var recorded clusterModel
	if d := st.Get(t.Context(), &recorded); d.HasError() {
		t.Fatal(d)
	}
	return recorded, diags
}
