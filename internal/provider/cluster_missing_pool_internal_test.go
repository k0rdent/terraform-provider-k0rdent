package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterCreateRecordsNullMetadataForAnOmittedPool(t *testing.T) {
	platform := hardwarePlatform(t, "cluster")
	platform.createState = "active"
	run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{nameNodePool: workersValue(2)}, nil)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)
	created := run.apply(t.Context(), null, plan)
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create: %v", errs)
	}
	assertOmittedWorkersMetadata(t, created.state)
}

func TestClusterUpgradeRecordsNullMetadataForAnOmittedPool(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, omitPoolsAt: 2}
	r := withMeta(&clusterResource{}, testClusterMeta(t, api.serve(t).URL, time.Minute))
	priorValues := clusterValues(verRef(1), verRef(1), 2, "active")
	// A legacy state can retain pool membership without an observed count.
	priorValues[nameNodePool] = withValues(t, workersValue(2), map[string]tftypes.Value{
		"workers": clusterPoolTFValueWithoutCount(t),
	})
	priorRaw, schema := testValue(t, r, priorValues)
	planRaw, _ := testValue(t, r, clusterValues(verRef(2), "", 2, ""))
	plan := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: schema.Schema}}
	markClusterPoolMetadataUnknown(t.Context(), &plan)
	if plan.Diagnostics.HasError() {
		t.Fatal(plan.Diagnostics.Errors())
	}
	prior := tfsdk.State{Raw: priorRaw, Schema: schema.Schema}
	resp := resource.UpdateResponse{State: prior}
	r.Update(t.Context(), resource.UpdateRequest{State: prior, Plan: plan.Plan}, &resp)
	if resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "The platform omitted a configured node pool") {
		t.Fatalf("upgrade: %s", diagText(resp.Diagnostics))
	}
	if got := stateAttr(t, resp.State, "cluster_type_resolved"); got != verRef(2) {
		t.Fatalf("upgrade reached %s, want %s", got, verRef(2))
	}
	assertOmittedWorkersMetadata(t, resp.State.Raw)
}

func assertOmittedWorkersMetadata(t *testing.T, state tftypes.Value) {
	t.Helper()
	p := tftypes.NewAttributePath().WithAttributeName(nameNodePool).WithElementKeyString("workers")
	value, _, err := tftypes.WalkAttributePath(state, p)
	if err != nil {
		t.Fatal(err)
	}
	workers, ok := value.(tftypes.Value)
	if !ok {
		t.Fatalf("workers pool = %v", value)
	}
	var attrs map[string]tftypes.Value
	if err := workers.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if got := attrs[nameNodeCount]; !got.Equal(tftypes.NewValue(tftypes.Number, 2)) {
		t.Errorf("node_count = %v, want the planned 2", got)
	}
	for _, name := range []string{nameLabels, nameTaints, nameEffectiveTaints} {
		if got := attrs[name]; !got.IsKnown() || !got.IsNull() {
			t.Errorf("%s = %v, want a known null", name, got)
		}
	}
}
