package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestUpgradeRecordsGrowthWhenTheFinalShrinkIsRefused(t *testing.T) {
	fixture := upgradeScaleReadback{api: upgradeAPI{bound: 1, state: "active", workers: 2,
		bounds: map[int][2]int{1: {2, 2}}}, cpuMin: 2}
	state, diags := fixture.run(t)
	if !diags.HasError() || !strings.Contains(diagText(diags), "shrink refused by fixture") || fixture.scales != 2 {
		t.Fatalf("writes = %d, diagnostics = %v, want growth followed by refused shrink", fixture.scales, diags)
	}
	if got := stateAttr(t, state, "cluster_type_resolved"); got != verRef(2) {
		t.Errorf("binding = %s, want %s", got, verRef(2))
	}
	requireUpgradePoolCount(t, state, "workers", 3)
	requireUpgradePoolCount(t, state, "cpu", 2)
}

type upgradeScaleReadback struct {
	api           upgradeAPI
	cpuMin        int
	omitOnFailure bool
	scales        int
}

func (f *upgradeScaleReadback) run(t *testing.T) (tfsdk.State, diag.Diagnostics) {
	t.Helper()
	f.api.decorateVersion = func(bound int, row map[string]any) {
		minimum := 1
		if bound == 1 {
			minimum = f.cpuMin
		}
		appendUpgradeTestPool(t, row, map[string]any{
			"id": "cpu", "role": "worker", "nodeCountMin": minimum, "nodeCountMax": 8,
		})
	}
	f.api.decorateRead = func(_ int, row map[string]any) {
		if f.omitOnFailure && f.scales > 0 {
			row["nodePools"] = []any{}
			row["operation"] = map[string]any{"executionId": f.api.execution, "status": "failed"}
			return
		}
		appendUpgradeTestPool(t, row, map[string]any{"id": "cpu", "nodeCount": 2})
	}
	server := httptest.NewServer(f.handler(t))
	t.Cleanup(server.Close)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, schema := testValue(t, r, upgradePoolsValue(t, 1, 2, 2))
	planRaw, _ := testValue(t, r, upgradePoolsValue(t, 2, 3, 1))
	var plan clusterModel
	if d := (tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}).Get(t.Context(), &plan); d.HasError() {
		t.Fatal(d)
	}
	state := tfsdk.State{Raw: raw, Schema: schema.Schema}
	h := heldTestCluster(r, identityHeld)
	diags := r.upgrade(clusterWriteContext(t.Context(), h), clusterRecording{h: h, plan: plan, state: &state, private: memPrivate{}}, nil, nil)
	return state, diags
}

func (f *upgradeScaleReadback) handler(t *testing.T) http.Handler {
	t.Helper()
	upgrades := f.api.handler(t)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/scale") {
			f.scales++
			if f.scales == 2 {
				writeTestError(t, w, http.StatusForbidden, "shrink refused by fixture")
				return
			}
		}
		upgrades.ServeHTTP(w, req)
	})
}

func upgradePoolsValue(t *testing.T, bound, workers, cpu int) map[string]tftypes.Value {
	t.Helper()
	values := clusterValues(verRef(bound), verRef(bound), workers, "active")
	values[nameNodePool] = withValues(t, workersValue(workers), map[string]tftypes.Value{"cpu": clusterPoolTFValue(cpu)})
	return values
}

func appendUpgradeTestPool(t *testing.T, row, pool map[string]any) {
	t.Helper()
	pools, ok := row["nodePools"].([]any)
	if !ok {
		t.Errorf("fixture node pools = %v", row["nodePools"])
		return
	}
	row["nodePools"] = append(pools, pool)
}

func requireUpgradePoolCount(t *testing.T, state tfsdk.State, id string, want int64) {
	t.Helper()
	var count types.Int64
	at := path.Root(nameNodePool).AtMapKey(id).AtName(nameNodeCount)
	if d := state.GetAttribute(t.Context(), at, &count); d.HasError() || count.ValueInt64() != want {
		t.Errorf("%s = %v, want %d: %v", at, count, want, d)
	}
}
