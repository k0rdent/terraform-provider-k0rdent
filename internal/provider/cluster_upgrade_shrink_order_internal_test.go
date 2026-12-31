package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestUpgradeWaitsToShrinkUntilGrowthFits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		shrinkMax  int32
		shrinkStep int
	}{
		{"can wait for growth", 8, 1},
		{"upgrade requires shrink first", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := upgradeOrderBounds(1, 2, 8)
			last := upgradeOrderBounds(2, 8, tc.shrinkMax)
			at, refusal := schedulePools(map[string]int{"grow": 2, "shrink": 4},
				map[string]int{"grow": 4, "shrink": 2}, upgradeRoute{bounds: []versionBounds{first, last}})
			if refusal != "" || at["grow"] != 1 || at["shrink"] != tc.shrinkStep {
				t.Fatalf("scale schedule = %v, refusal = %q, want growth at 1 and shrink at %d", at, refusal, tc.shrinkStep)
			}
			t.Logf("growth to 4 needs version 2 (version 1 max 2), shrink from 4 to 2 scheduled on route index %d (version 2 max %d)", at["shrink"], tc.shrinkMax)
		})
	}
}

func upgradeOrderBounds(version int32, growthMax, shrinkMax int32) versionBounds {
	return versionBounds{number: version, pools: map[string]k0rdent.ClusterTypeNodePool{
		"grow":   {NodeCountMax: &growthMax},
		"shrink": {NodeCountMax: &shrinkMax},
	}}
}

func TestUpgradeGrowthAndShrinkFollowTheBoundsAcrossVersions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		shrinkMax int
		writes    string
	}{
		{"can keep the old nodes", 8, "[upgrade 2 upgrade 4 grow 4 scale 2]"},
		{"version 2 requires fewer nodes", 2, "[scale 2 upgrade 2 upgrade 4 grow 4]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkUpgradeScaleOrder(t, tc.shrinkMax, tc.writes)
		})
	}
}

func checkUpgradeScaleOrder(t *testing.T, shrinkMax int, wantWrites string) {
	t.Helper()
	api := &upgradeAPI{bound: 1, state: "active", workers: 4, bounds: map[int][2]int{2: {1, shrinkMax}}}
	cpu := 2
	api.decorateVersion = func(bound int, row map[string]any) {
		appendUpgradeTestPool(t, row, map[string]any{
			"id": "cpu", "role": "worker", "nodeCountMax": orderGrowthMax(bound),
		})
	}
	api.decorateRead = func(_ int, row map[string]any) {
		appendUpgradeTestPool(t, row, map[string]any{"id": "cpu", "nodeCount": cpu})
	}
	server := httptest.NewServer(orderScaleHandler(t, api, &cpu))
	t.Cleanup(server.Close)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, schema := testValue(t, r, upgradePoolsValue(t, 1, 4, 2))
	planRaw, _ := testValue(t, r, upgradePoolsValue(t, 4, 2, 4))
	var plan clusterModel
	if d := (tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}).Get(t.Context(), &plan); d.HasError() {
		t.Fatal(d)
	}
	state := tfsdk.State{Raw: raw, Schema: schema.Schema}
	h := heldTestCluster(r, identityHeld)
	if d := r.upgrade(clusterWriteContext(t.Context(), h), clusterRecording{h: h, plan: plan, state: &state, private: memPrivate{}}, nil, nil); d.HasError() {
		t.Fatal(d)
	}
	if got := fmt.Sprint(api.calls); got != wantWrites {
		t.Fatalf("API writes = %s, want %s", got, wantWrites)
	}
	t.Logf("API writes %v with version 2 workers maximum %d and CPU maximum 2 until version 4", api.calls, shrinkMax)
}

func orderScaleHandler(t *testing.T, api *upgradeAPI, cpu *int) http.Handler {
	t.Helper()
	next := api.handler(t)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/scale") {
			next.ServeHTTP(w, req)
			return
		}
		raw, err := io.ReadAll(req.Body)
		var scale k0rdent.ClusterScaleRequest
		if err != nil || json.Unmarshal(raw, &scale) != nil || len(scale.NodePools) != 1 {
			t.Error("the scale request must contain one pool")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pool := scale.NodePools[0]
		if pool.Id != "cpu" {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			next.ServeHTTP(w, req)
			return
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		api.calls = append(api.calls, fmt.Sprint("grow ", pool.NodeCount))
		if pool.NodeCount > orderGrowthMax(api.bound) {
			refuseWith(w, http.StatusUnprocessableEntity)
			return
		}
		*cpu = pool.NodeCount
		writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(api.bound), "state": api.state})
	})
}

func orderGrowthMax(bound int) int {
	if bound < 4 {
		return 2
	}
	return 8
}
