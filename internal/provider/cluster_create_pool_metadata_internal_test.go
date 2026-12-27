package provider

import (
	"context"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type poolMetadataCase struct {
	name, ref  string
	source     map[string]any
	wantLabels types.Map
	wantTaints types.List
	reads      int
}

func TestPlanCreatePoolMetadata(t *testing.T) {
	ctx := t.Context()
	gpu := map[string]any{
		"id":     "workers",
		"labels": map[string]string{"accelerator": "gpu"},
		"taints": []map[string]string{
			{"key": "gpu", "effect": "PreferNoSchedule"},
			{"key": "gpu", "effect": "NoSchedule", "value": "training"},
			{"key": "dedicated", "effect": "NoSchedule"},
		},
	}
	labels := types.MapValueMust(types.StringType, map[string]attr.Value{"accelerator": types.StringValue("gpu")})
	taints, diags := types.ListValueFrom(ctx, nodeTaintObjectType(), []nodeTaintModel{
		{Key: types.StringValue("dedicated"), Effect: types.StringValue("NoSchedule"), Value: types.StringNull()},
		{Key: types.StringValue("gpu"), Effect: types.StringValue("NoSchedule"), Value: types.StringValue("training")},
		{Key: types.StringValue("gpu"), Effect: types.StringValue("PreferNoSchedule"), Value: types.StringNull()},
	})
	if diags.HasError() {
		t.Fatal(diags.Errors())
	}
	unknownLabels := types.MapUnknown(types.StringType)
	unknownTaints := types.ListUnknown(nodeTaintObjectType())
	nullLabels := types.MapNull(types.StringType)
	nullTaints := types.ListNull(nodeTaintObjectType())
	for _, tc := range []poolMetadataCase{
		{"pin", verRef(2), gpu, labels, taints, 1},
		{"head", upgradeTypeRef, gpu, labels, taints, 1},
		{"missing fields", verRef(2), map[string]any{"id": "workers"}, unknownLabels, unknownTaints, 1},
		{"empty fields", verRef(2), map[string]any{"id": "workers", "labels": nil, "taints": []any{}}, nullLabels, nullTaints, 1},
		{"missing pool", verRef(2), map[string]any{"id": "other"}, unknownLabels, unknownTaints, 1},
		{"lookup failure", verRef(2), nil, unknownLabels, unknownTaints, 1},
		{"invalid pin", upgradeTypeRef + "/versions/bad", gpu, unknownLabels, unknownTaints, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.checkPlan(ctx, t) })
	}
}

func (tc poolMetadataCase) checkPlan(ctx context.Context, t *testing.T) {
	t.Helper()
	reads := 0
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reads++
		tc.serveCatalog(t, w, req)
	}))
	r := withMeta(&clusterResource{}, &Meta{Client: client})
	raw, schema := testValue(t, r, clusterValues(tc.ref, "", 2, ""))
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: schema.Schema}}
	markClusterPoolMetadataUnknown(ctx, &resp)
	r.planCreatePoolMetadata(ctx, &resp)
	if !tc.wantLabels.IsUnknown() && !tc.wantTaints.IsUnknown() {
		// A second pass with known metadata needs no catalog read.
		r.planCreatePoolMetadata(ctx, &resp)
	}
	var got clusterNodePoolModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool).AtMapKey("workers"), &got)...)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	if reads != tc.reads {
		t.Errorf("catalog reads = %d, want %d", reads, tc.reads)
	}
	if !got.Labels.Equal(tc.wantLabels) || !got.Taints.Equal(tc.wantTaints) {
		t.Errorf("labels = %s, taints = %s, want %s and %s", got.Labels, got.Taints, tc.wantLabels, tc.wantTaints)
	}
}

func (tc poolMetadataCase) serveCatalog(t *testing.T, w http.ResponseWriter, req *http.Request) {
	t.Helper()
	if req.Method != http.MethodGet || req.URL.Path != tc.ref {
		t.Errorf("got %s %s, want GET %s", req.Method, req.URL.Path, tc.ref)
	}
	if tc.source == nil {
		http.NotFound(w, req)
		return
	}
	writeJSON(w, map[string]any{"status": "available", "id": "gpu", "versionId": ver(2), "nodePools": []any{tc.source}})
}
