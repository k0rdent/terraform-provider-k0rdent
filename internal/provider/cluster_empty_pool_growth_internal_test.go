package provider

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	renameWrite = "PATCH " + identityPath
	scaleWrite  = "POST " + identityPath + "/scale"
)

// A pool grows from zero as it does from one: the plan has no warning, and the
// apply sends one scale request.
func TestClusterGrowsAPool(t *testing.T) {
	for name, start := range map[string]int{"from zero": 0, "from one": 1} {
		t.Run(name, func(t *testing.T) {
			api := growthAPI(start)
			var writes []string
			run, state, private := importedGrowth(t, api, &writes, start)
			plan := run.plan(state, private)
			if len(plan.warnings) != 0 || len(plan.replace) != 0 {
				t.Fatalf("want an in-place plan with no warning, got warnings %v and replacements %v", plan.warnings, plan.replace)
			}
			got := run.apply(t.Context(), state, plan)
			if errs := diagnosticErrors(got.diags); len(errs) != 0 || api.workers != 2 || !slices.Equal(writes, []string{renameWrite, scaleWrite}) {
				t.Errorf("apply: %v, writes %v, %d workers, want a rename, one scale and 2 workers", errs, writes, api.workers)
			}
			if pools := recoveryValue(t, got.state, nameNodePool); !pools.Equal(workersValue(2)) {
				t.Errorf("recorded pools = %v, want workers at 2", pools)
			}
		})
	}
}

// A platform can accept growth and settle without it, as API versions before
// v1.3.2 could for an empty pool. The apply has to fail and leave the growth in
// the next plan.
func TestClusterGrowthTheClusterNeverShowsFails(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start      int
		omitted    bool
		says, omit string
	}{
		{name: "empty pool stays out of the reads", omitted: true, says: "doesn't list pool"},
		{name: "empty pool stays at zero", says: "reports 0 node(s) in pool"},
		{name: "pool with a node stays at one", start: 1, says: "reports 1 node(s) in pool", omit: "from zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := growthAPI(tc.start)
			var writes []string
			run, state, private := importedGrowth(t, api, &writes, tc.start)
			api.decorateRead = func(_ int, body map[string]any) {
				if !slices.Contains(writes, scaleWrite) || body["state"] != settledState {
					return
				}
				if tc.omitted {
					body["nodePools"] = []any{}
				} else {
					body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": tc.start}}
				}
			}
			got := run.apply(t.Context(), state, run.plan(state, private))
			errs := diagnosticErrors(got.diags)
			if len(errs) != 1 || !strings.Contains(errs[0], "The node pool didn't grow") || !strings.Contains(errs[0], tc.says) {
				t.Fatalf("apply errors = %v, want one saying the platform %s", errs, tc.says)
			}
			if tc.omit != "" && strings.Contains(errs[0], tc.omit) {
				t.Errorf("the error for a pool that had a node says %q: %s", tc.omit, errs[0])
			}
			if pools := recoveryValue(t, got.state, nameNodePool); !pools.Equal(workersValue(tc.start)) {
				t.Errorf("state records %v, want workers at %d", pools, tc.start)
			}
			refreshed, private := run.read(got.state, got.private)
			if next := run.plan(refreshed, private); !recoveryValue(t, next.state, nameNodePool).Equal(workersValue(2)) || refreshed.Equal(next.state) {
				t.Error("the next plan doesn't offer the growth again")
			}
		})
	}
}

// One read that leaves the grown pool out doesn't fail the apply, whichever
// read that is.
func TestClusterGrowthSurvivesOneSparseRead(t *testing.T) {
	for sparse := 1; sparse <= 8; sparse++ {
		api := growthAPI(0)
		var writes []string
		run, state, private := importedGrowth(t, api, &writes, 0)
		reads := 0
		api.decorateRead = func(_ int, body map[string]any) {
			if !slices.Contains(writes, scaleWrite) || body["state"] != settledState {
				return
			}
			if reads++; reads == sparse {
				body["nodePools"] = []any{}
			}
		}
		got := run.apply(t.Context(), state, run.plan(state, private))
		if errs := diagnosticErrors(got.diags); len(errs) != 0 {
			t.Errorf("active read %d of %d left the pool out: %v", sparse, reads, errs)
		}
		if pools := recoveryValue(t, got.state, nameNodePool); !pools.Equal(workersValue(2)) {
			t.Errorf("active read %d of %d left the pool out: state records %v, want 2 workers", sparse, reads, pools)
		}
	}
}

// An import can read a cluster whose platform leaves an empty pool out.
// Growing that pool is still one scale request.
func TestClusterGrowsAPoolTheReadsOmit(t *testing.T) {
	api := growthAPI(0)
	var writes []string
	api.decorateRead = func(_ int, body map[string]any) {
		if !slices.Contains(writes, scaleWrite) {
			body["nodePools"] = []any{}
		}
	}
	run, state, private := importedGrowth(t, api, &writes, -1)
	got := run.apply(t.Context(), state, run.plan(state, private))
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || api.workers != 2 || !slices.Contains(writes, scaleWrite) {
		t.Errorf("apply: %v, writes %v, %d workers, want one scale to 2", errs, writes, api.workers)
	}
}

// The rename goes out before the scale. A count that changes in between
// belongs to somebody else, so the saved plan stops there.
func TestClusterGrowthRechecksAfterRename(t *testing.T) {
	for _, tc := range []struct {
		name     string
		changeAt int
		omit     bool
	}{
		{"unchanged", 0, false},
		{"omitted before send", 2, true},
		{"zero before send", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes []string
			api := poolAfterRename(&writes, tc.changeAt, tc.omit)
			run, state, private := importedGrowth(t, api, &writes, 1)
			got := run.apply(t.Context(), state, run.plan(state, private))
			errs := strings.Join(diagnosticErrors(got.diags), " ")
			if tc.changeAt == 0 {
				if errs != "" || !slices.Equal(writes, []string{renameWrite, scaleWrite}) {
					t.Errorf("apply: %s, writes %v, want the rename and one scale", errs, writes)
				}
				return
			}
			if !strings.Contains(errs, `node pool "workers" changed since the plan`) || !slices.Equal(writes, []string{renameWrite}) {
				t.Errorf("apply: %s, writes %v, want a stop after the rename", errs, writes)
			}
			if text := protoDiagText(got.diags); !strings.Contains(text, "The metadata update was sent") {
				t.Errorf("the failed apply doesn't say what it sent: %s", text)
			}
		})
	}
}

// The first read confirms the rename. The second checks the cluster before the scale request.
func poolAfterRename(writes *[]string, changeAt int, omit bool) *upgradeAPI {
	api := growthAPI(1)
	reads := 0
	api.decorateRead = func(_ int, body map[string]any) {
		if len(*writes) != 1 || changeAt == 0 {
			return
		}
		reads++
		if reads < changeAt {
			return
		}
		if omit {
			delete(body, "nodePools")
			return
		}
		body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 0}}
	}
	return api
}

func TestClusterGrowthKeepsDrainSeparate(t *testing.T) {
	u := clusterUpdate{confirmedPoolCounts: map[string]int64{"workers": 1}}
	want := map[string]int{"workers": 2, "services": 0}
	have := map[string]int{"workers": 1, "services": 2}
	u.discardCarriedCounts(want, have)
	up, down := poolChanges(want, have)
	if len(up.NodePools) != 1 || up.NodePools[0].Id != "workers" || len(down.NodePools) != 1 || down.NodePools[0].Id != "services" {
		t.Fatalf("growth %v and drain %v must be separate", up, down)
	}
}

func TestClusterPoolCountsUseAFreshReadForAnOmittedPool(t *testing.T) {
	var writes []string
	api := growthAPI(1)
	r := recordedScaleResource(t, api, &writes)
	u := clusterUpdate{r: r, h: heldTestCluster(r, identityHeld), confirmedPoolCounts: map[string]int64{}}
	u.plan.NodePool = clusterPoolMap(t, map[string]attr.Value{"workers": types.Int64Value(2)})
	u.observed.NodePool = clusterPoolMap(t, map[string]attr.Value{})
	_, have, ds := u.poolCounts(t.Context(), u.observed)
	if ds.HasError() || have["workers"] != 1 || api.clusterGET == 0 || len(writes) != 0 {
		t.Fatalf("expected one worker from a read and no writes, got %v after %d reads, %v, %v", have, api.clusterGET, writes, ds)
	}
}

func growthAPI(workers int) *upgradeAPI {
	return &upgradeAPI{bound: 1, state: settledState, workers: workers, trackScales: true, bounds: map[int][2]int{1: {0, 8}}}
}

// importedGrowth imports the cluster and configures a rename with growth to two
// workers. Import has to record the pool at start, or no pool when negative.
func importedGrowth(t *testing.T, api *upgradeAPI, writes *[]string, start int) (*protocolRun, tftypes.Value, []byte) {
	t.Helper()
	cfg := clusterValues(verRef(1), "", 2, "")
	cfg[nameDisplayName] = str("change while growing")
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, recordedScaleProvider(t, api, writes))
	state, private := importProtocolCluster(t, run, "test/test/c1")
	pools := recoveryValue(t, state, nameNodePool)
	if start >= 0 && !pools.Equal(workersValue(start)) {
		t.Fatalf("imported pools = %v, want workers at %d", pools, start)
	}
	var recorded map[string]tftypes.Value
	if err := pools.As(&recorded); err != nil || start < 0 && len(recorded) != 0 {
		t.Fatalf("imported pools = %v, want none: %v", pools, err)
	}
	return run, state, private
}

func recordedScaleProvider(t *testing.T, api *upgradeAPI, writes *[]string) *protocolHandlerProvider {
	t.Helper()
	return &protocolHandlerProvider{
		t:          t,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		handler:    recordingWrites(api.handler(t), writes),
	}
}

func recordingWrites(handler http.Handler, writes *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			*writes = append(*writes, req.Method+" "+req.URL.Path)
		}
		handler.ServeHTTP(w, req)
	})
}

func recordedScaleResource(t *testing.T, api *upgradeAPI, writes *[]string) *clusterResource {
	t.Helper()
	meta := testClusterMeta(t, "https://test.invalid", time.Second)
	meta.Client = testHandlerClient(t, recordingWrites(api.handler(t), writes))
	return withMeta(&clusterResource{}, meta)
}

func clusterPoolTFValueWithoutCount(t *testing.T) tftypes.Value {
	t.Helper()
	return withValues(t, clusterPoolTFValue(0), map[string]tftypes.Value{
		nameNodeCount: tftypes.NewValue(tftypes.Number, nil),
	})
}
