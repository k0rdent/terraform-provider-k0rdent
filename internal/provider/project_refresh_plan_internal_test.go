package provider

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestProjectRefreshTracksTheNextPlan(t *testing.T) {
	t.Parallel()
	api := &projectAPI{get: func(int) (int, map[string]any) {
		body := projectBody("active", "", "")
		body["region"] = "test"
		return http.StatusOK, body
	}}
	server := api.serve(t)
	t.Cleanup(server.Close)
	r := withMeta(&projectResource{}, testClusterMeta(t, server.URL, time.Minute))
	state := projectState(t, map[string]tftypes.Value{"region": str("test"), "uid": str(heldUpdateUID)})
	read := resource.ReadRequest{State: state}
	refreshed := resource.ReadResponse{State: state}
	freshPrivate(t, &read.Private, nil)
	freshPrivate(t, &refreshed.Private, nil)
	r.Read(t.Context(), read, &refreshed)
	if len(refreshed.Diagnostics) != 0 || refreshed.State.Raw.IsNull() {
		t.Fatalf("project refresh did not keep the row: %v", refreshed.Diagnostics)
	}

	// One project takes the refreshed project's ID, and a fresh create takes
	// that project's old ID. The guard needs the refreshed project's plan to
	// distinguish a new address from a tainted row completing an exchange.
	held := plannedID{kind: projectResourceSuffix, region: "test", project: "org-ml", id: "cp-production"}
	moving := held
	moving.id = "cp-moving"
	plans := &r.meta.plannedIDs
	plans.row(moving, "moving-project", "", false)
	plans.create(held, "moving-project")
	plans.create(moving, "")
	ids, planned := plans.openExchange()
	if !slices.Equal(ids, []plannedID{moving, held}) {
		t.Fatalf("exchange guard found %v, want a pending plan for %s", ids, held.id)
	}

	removed := tftypes.NewValue(state.Raw.Type(), nil)
	destroy := tfsdk.Plan{Raw: removed, Schema: state.Schema}
	request := resource.ModifyPlanRequest{State: refreshed.State, Plan: destroy, Private: refreshed.Private,
		Config: tfsdk.Config{Raw: removed, Schema: state.Schema}}
	response := resource.ModifyPlanResponse{Plan: destroy}
	freshPrivate(t, &response.Private, nil)
	r.ModifyPlan(t.Context(), request, &response)
	if response.Diagnostics.HasError() || !response.Plan.Raw.IsNull() {
		t.Fatalf("planning the project removal failed: %v", response.Diagnostics)
	}
	select {
	case <-planned:
	default:
		t.Error("planning the removal did not wake the exchange guard")
	}
}
