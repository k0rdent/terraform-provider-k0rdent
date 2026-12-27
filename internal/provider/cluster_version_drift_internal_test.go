package provider

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestClusterVersionDriftFromV010RefreshedState(t *testing.T) {
	api := &upgradeAPI{bound: 4, workers: 2, state: "active", decorateRead: func(_ int, body map[string]any) {
		body["displayName"] = "old"
	}}
	p := &ownedVPCWaitProvider{
		t: t, aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		handler: api.handler(t),
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), nameClusterType: str(verRef(2)), nameDisplayName: str("old"), nameNodePool: workersValue(2),
	}, nil, p)
	// v0.1.0 wrote the returned binding into both fields on refresh.
	prior, private := run.read(legacyPoolRow(t, run, verRef(4), 2), legacyUID(t, identityHeld))
	plan := run.plan(prior, private)
	if warnings := strings.Join(plan.warnings, "\n"); !strings.Contains(warnings, "Cluster version advanced outside Terraform") ||
		strings.Contains(warnings, versionRefusal) || len(plan.replace) != 0 {
		t.Errorf("unchanged declaration: warnings %v, replacements %v", plan.warnings, plan.replace)
	}
	if got := recoveryValue(t, plan.state, "cluster_type_resolved"); !got.Equal(str(verRef(4))) {
		t.Errorf("planned binding = %v, want version 4", got)
	}
	result := run.apply(t.Context(), prior, plan)
	if len(diagnosticErrors(result.diags)) != 0 {
		t.Fatalf("recording the declaration: %s", protoDiagText(result.diags))
	}
	conforms(t, plan.state, result.state)
	refreshed, private := run.read(result.state, result.private)
	if next := run.plan(refreshed, private); !next.state.Equal(refreshed) {
		t.Error("the plan after recording the declaration has changes")
	}
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
	assertClusterDowngradeRefused(t, run, refreshed, private)
	if len(api.calls) != 0 {
		t.Errorf("writes = %v, want zero", api.calls)
	}
}

func TestClusterV010LegacyPinAllowsDisplayNameEdit(t *testing.T) {
	const renamed = "renamed"
	displayName := "old"
	api := &upgradeAPI{bound: 4, workers: 2, state: "active", decorateRead: func(_ int, body map[string]any) {
		body["displayName"] = displayName
	}}
	handler := http.NewServeMux()
	handler.Handle("/", api.handler(t))
	handler.HandleFunc("PATCH /v1/regions/{r}/projects/{p}/compute/clusters/{id}", func(w http.ResponseWriter, req *http.Request) {
		var patch k0rdent.ClusterUpdateRequest
		if err := json.NewDecoder(req.Body).Decode(&patch); err != nil || patch.DisplayName == nil {
			t.Errorf("expected a display name PATCH, got %+v: %v", patch, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		displayName = *patch.DisplayName
		api.calls = append(api.calls, "update")
		writeJSON(w, map[string]any{"id": "c1", "clusterType": verRef(4), "state": "active", "displayName": displayName})
	})
	run := legacyVersionDriftRun(t, handler, 2)
	prior, private := run.read(legacyPoolRow(t, run, verRef(4), 2), legacyUID(t, identityHeld))
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameDisplayName: str(renamed)})
	result := reconcileLegacyPin(t, run, prior, private, 2, 4)
	if !slices.Equal(api.calls, []string{"update"}) || displayName != renamed {
		t.Errorf("display name = %q, writes = %v, want %q and one metadata PATCH", displayName, api.calls, renamed)
	}
	refreshed, private := run.read(result.state, result.private)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
	assertClusterDowngradeRefused(t, run, refreshed, private)
	if !slices.Equal(api.calls, []string{"update"}) {
		t.Errorf("writes after refusal = %v, want only the metadata PATCH", api.calls)
	}
}

func TestClusterV010LegacyPinOnlyEditReconcilesOnce(t *testing.T) {
	t.Run("live pin from v0.1.0", func(t *testing.T) {
		api := &upgradeAPI{bound: 2, workers: 2, state: "active", decorateRead: legacyDisplayName}
		run := legacyVersionDriftRun(t, api.handler(t), 2)
		prior, private := run.read(legacyPoolRow(t, run, verRef(2), 2), legacyUID(t, identityHeld))
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
		reconcileLegacyPin(t, run, prior, private, 1, 2)
		if len(api.calls) != 0 {
			t.Errorf("writes = %v, want zero", api.calls)
		}
	})
	t.Run("advanced binding", func(t *testing.T) {
		api := &upgradeAPI{bound: 4, workers: 2, state: "active", decorateRead: legacyDisplayName}
		run := legacyVersionDriftRun(t, api.handler(t), 4)
		prior, private := run.read(legacyPoolRow(t, run, verRef(4), 2), legacyUID(t, identityHeld))
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(2))})
		result := reconcileLegacyPin(t, run, prior, private, 2, 4)
		refreshed, private := run.read(result.state, result.private)
		run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
		assertClusterDowngradeRefused(t, run, refreshed, private)
		if len(api.calls) != 0 {
			t.Errorf("writes = %v, want zero", api.calls)
		}
	})
}

func legacyDisplayName(_ int, body map[string]any) {
	body["displayName"] = "old"
}

func legacyVersionDriftRun(t *testing.T, handler http.Handler, pin int) *protocolRun {
	t.Helper()
	p := &ownedVPCWaitProvider{t: t, aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler}
	return newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), nameClusterType: str(verRef(pin)), nameDisplayName: str("old"), nameNodePool: workersValue(2),
	}, nil, p)
}

func reconcileLegacyPin(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte, pin, bound int) applied {
	t.Helper()
	plan := run.plan(prior, private)
	if warnings := strings.Join(plan.warnings, "\n"); !strings.Contains(warnings, "Cluster version advanced outside Terraform") ||
		strings.Contains(warnings, versionRefusal) || len(plan.replace) != 0 {
		t.Errorf("legacy declaration: warnings %v, replacements %v", plan.warnings, plan.replace)
	}
	if got := recoveryValue(t, plan.state, "cluster_type_resolved"); !got.Equal(str(verRef(bound))) {
		t.Errorf("planned binding = %v, want version %d", got, bound)
	}
	result := run.apply(t.Context(), prior, plan)
	if len(diagnosticErrors(result.diags)) != 0 {
		t.Fatalf("recording the declaration: %s", protoDiagText(result.diags))
	}
	conforms(t, plan.state, result.state)
	refreshed, private := run.read(result.state, result.private)
	if got := recoveryValue(t, refreshed, nameClusterType); !got.Equal(str(verRef(pin))) {
		t.Errorf("refreshed pin = %v, want version %d", got, pin)
	}
	if next := run.plan(refreshed, private); !next.state.Equal(refreshed) {
		t.Error("the plan after recording the declaration has changes")
	}
	return result
}

func assertClusterDowngradeRefused(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte) {
	t.Helper()
	edited := run.plan(prior, private)
	if !strings.Contains(strings.Join(edited.warnings, "\n"), versionRefusal) {
		t.Errorf("explicit downgrade plan: %v", edited.warnings)
	}
	refused := run.apply(t.Context(), prior, edited)
	if !strings.Contains(strings.Join(diagnosticErrors(refused.diags), "\n"), "forward-only") {
		t.Errorf("explicit downgrade: %s", protoDiagText(refused.diags))
	}
}

func TestClusterSavedPlanRefusesChangedClusterType(t *testing.T) {
	r, api, req := versionDriftFixture(t, verRef(2))
	api.decorateRead = func(_ int, body map[string]any) {
		body["clusterType"] = strings.Replace(verRef(4), "/gpu/", "/other/", 1)
	}
	plan := tfsdk.Plan(req.State)
	if ds := plan.SetAttribute(t.Context(), path.Root(nameDisplayName), "saved edit"); ds.HasError() {
		t.Fatal(ds)
	}
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), resource.UpdateRequest{
		Config: tfsdk.Config(plan), Plan: plan, State: req.State, Private: req.Private,
	}, &resp)
	if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "Cluster binding changed since the plan") {
		t.Errorf("saved plan diagnostics: %v", resp.Diagnostics)
	}
	if len(api.calls) != 0 {
		t.Errorf("writes = %v, want zero", api.calls)
	}
}

func TestClusterVersionDriftRefresh(t *testing.T) {
	r, api, req := versionDriftFixture(t, verRef(2))
	refreshed := resource.ReadResponse{State: req.State, Private: req.Private}
	r.Read(t.Context(), req, &refreshed)
	if refreshed.Diagnostics.HasError() {
		t.Fatal(refreshed.Diagnostics)
	}
	for attr, want := range map[string]string{
		nameClusterType: verRef(2), "cluster_type_resolved": verRef(4), nameKubernetesVersion: k8sAt(4),
	} {
		var got types.String
		if ds := refreshed.State.GetAttribute(t.Context(), path.Root(attr), &got); ds.HasError() || got.ValueString() != want {
			t.Errorf("%s after refresh = %q, want %q: %v", attr, got.ValueString(), want, ds)
		}
	}
	plan := tfsdk.Plan(refreshed.State)
	if ds := plan.SetAttribute(t.Context(), path.Root(nameClusterType), verRef(2)); ds.HasError() {
		t.Fatal(ds)
	}
	res := resource.ModifyPlanResponse{Plan: plan, Private: refreshed.Private}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: tfsdk.Config(plan), Plan: plan, State: refreshed.State, Private: refreshed.Private,
	}, &res)
	if res.Diagnostics.HasError() || !hasWarning(res.Diagnostics, "Cluster version advanced outside Terraform") {
		t.Errorf("unchanged pin plan diagnostics: %v", res.Diagnostics)
	}
	if !res.Plan.Raw.Equal(refreshed.State.Raw) || len(api.calls) != 0 {
		t.Errorf("unchanged pin planned changes or sent writes: %v", api.calls)
	}
}

func versionDriftFixture(t *testing.T, previousBinding string) (*clusterResource, *upgradeAPI, resource.ReadRequest) {
	t.Helper()
	api := &upgradeAPI{bound: 4, workers: 2, state: "active"}
	r := withMeta(&clusterResource{}, &Meta{
		Client: testHandlerClient(t, api.handler(t)), Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Second, Interval: time.Microsecond},
	})
	raw, schema := testValue(t, r, clusterValues(verRef(2), previousBinding, 2, "active"))
	req := resource.ReadRequest{State: tfsdk.State{Raw: raw, Schema: schema.Schema}}
	setHeldUID(t, &req.Private, identityHeld)
	return r, api, req
}

func TestClusterVersionDriftAmbiguousState(t *testing.T) {
	r, api, req := versionDriftFixture(t, "")
	refreshed := resource.ReadResponse{State: req.State, Private: req.Private}
	r.Read(t.Context(), req, &refreshed)
	plan := tfsdk.Plan(refreshed.State)
	resp := resource.ModifyPlanResponse{Plan: plan, Private: refreshed.Private}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: tfsdk.Config(plan), Plan: plan, State: refreshed.State, Private: refreshed.Private,
	}, &resp)
	if refreshed.Diagnostics.HasError() || resp.Diagnostics.HasError() ||
		!hasWarning(resp.Diagnostics, "Cluster version intent is uncertain") ||
		!resp.Plan.Raw.Equal(refreshed.State.Raw) || len(api.calls) != 0 {
		t.Fatalf("ambiguous row: refresh %v, plan %v, writes %v", refreshed.Diagnostics, resp.Diagnostics, api.calls)
	}
	if pin := stateAttr(t, refreshed.State, nameClusterType); pin != verRef(2) {
		t.Errorf("recorded pin = %q, want %q", pin, verRef(2))
	}
}

func TestClusterVersionDriftUpdate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		refresh      bool
		pin, workers int
		writes       []string
		refusal      string
	}{
		{name: "stale saved plan", pin: 2, workers: 3, refusal: "Cluster binding changed since the plan"},
		{name: "unchanged pin with scale", refresh: true, pin: 2, workers: 3, writes: []string{"scale 3"}},
		{name: "explicit downgrade", refresh: true, pin: 1, workers: 2, refusal: "forward-only"},
		{name: "explicit forward", refresh: true, pin: 5, workers: 2, writes: []string{"upgrade 5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, api, req := versionDriftFixture(t, verRef(2))
			resp := applyClusterDriftPlan(t, r, req, tc.pin, tc.workers, tc.refresh)
			if tc.refusal != "" {
				if !strings.Contains(diagText(resp.Diagnostics), tc.refusal) || !resp.Diagnostics.HasError() {
					t.Errorf("expected %q, got %v", tc.refusal, resp.Diagnostics)
				}
			} else if resp.Diagnostics.HasError() {
				t.Errorf("update: %v", resp.Diagnostics)
			} else if got := stateAttr(t, resp.State, nameClusterType); got != verRef(tc.pin) {
				t.Errorf("published pin = %q, want %q", got, verRef(tc.pin))
			}
			if !slices.Equal(api.calls, tc.writes) {
				t.Errorf("writes = %v, want %v", api.calls, tc.writes)
			}
		})
	}
}

func applyClusterDriftPlan(t *testing.T, r *clusterResource, req resource.ReadRequest, pin, workers int, refresh bool) resource.UpdateResponse {
	t.Helper()
	if refresh {
		refreshed := resource.ReadResponse{State: req.State, Private: req.Private}
		r.Read(t.Context(), req, &refreshed)
		if refreshed.Diagnostics.HasError() {
			t.Fatal(refreshed.Diagnostics)
		}
		req.State, req.Private = refreshed.State, refreshed.Private
	}
	planned := tfsdk.Plan(req.State)
	for name, value := range map[string]tftypes.Value{nameClusterType: str(verRef(pin)), nameNodePool: workersValue(workers)} {
		if ds := planned.SetAttribute(t.Context(), path.Root(name), value); ds.HasError() {
			t.Fatal(ds)
		}
	}
	config := tfsdk.Config(planned)
	if refresh {
		resp := resource.ModifyPlanResponse{Plan: planned, Private: req.Private}
		r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{Config: config, Plan: planned, State: req.State, Private: req.Private}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatal(resp.Diagnostics)
		}
		planned = resp.Plan
	}
	resp := resource.UpdateResponse{State: req.State, Private: req.Private}
	r.Update(t.Context(), resource.UpdateRequest{Config: config, Plan: planned, State: req.State, Private: req.Private}, &resp)
	return resp
}
