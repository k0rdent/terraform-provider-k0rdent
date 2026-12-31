package provider

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type poolUpgradeProvider struct{ *protocolHandlerProvider }

func (p poolUpgradeProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	p.protocolHandlerProvider.Configure(ctx, req, resp)
	if !resp.Diagnostics.HasError() {
		p.meta.syntheticUpgradePoolGrowth = true
	}
}

// Version 2 introduces system at its only allowed count. The upgrade creates
// that pool, so even an explicit count of one needs no scale request.
func TestClusterUpgradeAddsPoolDuringRecovery(t *testing.T) {
	const (
		missingWorkers = "reports no pool \"workers\""
		missingSystem  = "doesn't list pool \"system\""
	)
	for _, tc := range []poolUpgradeCase{
		{"active cluster", "active", true, "", 2, ""},
		{"recover with default pool", creatingState, false, "", 2, ""},
		{"recover with explicit pool", creatingState, true, "", 2, ""},
		{"existing pool disappeared after plan", creatingState, false, "workers", 1, missingWorkers},
		{"new pool still missing after upgrade", creatingState, true, "system", 2, missingSystem},
	} {
		t.Run(tc.name, tc.run)
	}
}

type poolUpgradeCase struct {
	name         string
	initial      string
	manageSystem bool
	omit         string
	wantVersion  int
	wantError    string
}

func (tc poolUpgradeCase) run(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: tc.initial, workers: 2}
	api.decorateRead = func(bound int, body map[string]any) {
		if body["state"] == creatingState {
			creatingUnderItsCreate(body)
		}
		if bound == 2 && tc.omit != "system" {
			body["nodePools"] = []any{
				map[string]any{"id": "workers", "nodeCount": 2},
				map[string]any{"id": "system", "nodeCount": 1},
			}
		}
	}
	var writes []string
	p := recordedScaleProvider(t, api, &writes)
	p.handler = withSystemPoolInVersionTwo(p.handler)
	cfg := map[string]tftypes.Value{"id": str("c1"), nameClusterType: str(verRef(1)), nameNodePool: workersValue(2)}
	cfg[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, poolUpgradeProvider{p})
	prior := withValues(t, run.config.Copy(), clusterValues(verRef(1), verRef(1), 2, tc.initial))
	prior, private := run.read(prior, nil)
	if !recoveryValue(t, prior, "state").Equal(str(tc.initial)) || protocolPrivateUID(t, private) != identityHeld {
		t.Fatalf("refresh lost the %s cluster", tc.initial)
	}
	plan := planPoolUpgrade(t, run, prior, private, tc.manageSystem)
	if len(writes) != 0 {
		t.Fatalf("writes before apply: %v", writes)
	}

	api.mu.Lock()
	api.state = "active"
	if tc.omit == "workers" {
		api.omitPoolsAt = 1
	}
	api.mu.Unlock()
	got := run.apply(t.Context(), prior, plan)
	tc.checkResult(t, api, writes, plan, got)
}

func (tc poolUpgradeCase) checkResult(t *testing.T, api *upgradeAPI, writes []string, plan protoPlan, got applied) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	api.mu.Lock()
	defer api.mu.Unlock()
	t.Logf("version %d, writes %v, errors %v", api.bound, writes, errs)
	if api.bound != tc.wantVersion || api.state != "active" {
		t.Errorf("want active version %d, got %s version %d", tc.wantVersion, api.state, api.bound)
	}
	if tc.wantVersion == 1 {
		if len(writes) != 0 {
			t.Errorf("unexpected writes before refusal: %v", writes)
		}
	} else if !slices.Equal(writes, []string{"POST " + identityPath + "/upgrade"}) || !slices.Equal(api.calls, []string{"upgrade 2"}) {
		t.Errorf("want only an upgrade to version 2, got %v (%v)", writes, api.calls)
	}

	tc.checkState(t, plan, got, errs)
}

func (tc poolUpgradeCase) checkState(t *testing.T, plan protoPlan, got applied, errs []string) {
	t.Helper()
	if tc.wantError != "" {
		if len(errs) != 1 || !strings.Contains(errs[0], tc.wantError) {
			t.Errorf("want error containing %q, got %v", tc.wantError, errs)
		}
		return
	}
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	if !recoveryValue(t, got.state, resolvedClusterType).Equal(str(verRef(2))) || protocolPrivateUID(t, got.private) != identityHeld {
		t.Fatal("expected the original cluster bound to version 2")
	}
}

func planPoolUpgrade(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte, manageSystem bool) protoPlan {
	t.Helper()
	cfg := map[string]tftypes.Value{"id": str("c1"), nameClusterType: str(verRef(2)), nameNodePool: workersValue(2)}
	if manageSystem {
		cfg[nameNodePool] = tftypes.NewValue(workersValue(2).Type(), map[string]tftypes.Value{
			"workers": clusterPoolTFValue(2), "system": clusterPoolTFValue(1),
		})
	}
	run.config = withValues(t, run.config.Copy(), cfg)
	if errs := run.validate(); len(errs) != 0 {
		t.Fatalf("invalid upgrade configuration: %v", errs)
	}
	plan := run.plan(prior, private)
	if len(plan.replace) != 0 || !strings.Contains(strings.Join(plan.warnings, " "), "upgrades the cluster in 1 step") {
		t.Fatalf("expected one in-place upgrade, replacement paths %v, warnings %v", plan.replace, plan.warnings)
	}
	if manageSystem {
		system := recoveryValue(t, recoveryValue(t, plan.state, nameNodePool), "system")
		if !recoveryValue(t, system, nameNodeCount).Equal(tftypes.NewValue(tftypes.Number, 1)) {
			t.Fatal("plan lost the requested system count")
		}
	}
	return plan
}

func withSystemPoolInVersionTwo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != verRef(2) {
			next.ServeHTTP(w, req)
			return
		}
		writeJSON(w, map[string]any{
			"id": "gpu", "version": 2,
			"k8s": map[string]any{"clusterTemplateName": "t", "clusterTemplateVersion": "v", "k0sVersion": k8sAt(2)},
			"nodePools": []any{
				map[string]any{"id": "workers", "role": "worker", "nodeCountMin": 1, "nodeCountMax": 8},
				map[string]any{"id": "system", "role": "worker", "nodeCountMin": 1, "nodeCountMax": 1, "nodeCountDefault": 1},
			},
		})
	})
}
