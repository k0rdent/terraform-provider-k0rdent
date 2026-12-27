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
		// A create not pinned to a version may bind to a newer one.
		{"head", upgradeTypeRef, gpu, unknownLabels, unknownTaints, 1},
		{"missing fields", verRef(2), map[string]any{"id": "workers"}, unknownLabels, unknownTaints, 1},
		{"empty fields", verRef(2), map[string]any{"id": "workers", "labels": nil, "taints": []any{}}, nullLabels, nullTaints, 1},
		{"missing pool", verRef(2), map[string]any{"id": "other"}, unknownLabels, unknownTaints, 1},
		{"lookup failure", verRef(2), nil, unknownLabels, unknownTaints, 1},
		{"invalid pin", upgradeTypeRef + "/versions/bad", gpu, unknownLabels, unknownTaints, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.checkPlan(ctx, t) })
	}
}

// A catalog pool without labels or taints plans none on an API from
// v1.3.2-rc.2, which leaves out only an empty set. An earlier or undeclared
// version leaves them unknown. `create_token` or `adopt_uid` may claim a cluster,
// which keeps its own sets, so both stay unknown whatever the catalog says.
func TestPlanCreatePoolMetadataFromThePinnedCatalog(t *testing.T) {
	ctx := t.Context()
	nullLabels, unknownLabels := types.MapNull(types.StringType), types.MapUnknown(types.StringType)
	nullTaints, unknownTaints := types.ListNull(nodeTaintObjectType()), types.ListUnknown(nodeTaintObjectType())
	gpuLabels := types.MapValueMust(types.StringType, map[string]attr.Value{"accelerator": types.StringValue("gpu")})
	gpuTaints, diags := types.ListValueFrom(ctx, nodeTaintObjectType(), []nodeTaintModel{
		{Key: types.StringValue("gpu"), Effect: types.StringValue("NoSchedule"), Value: types.StringNull()},
	})
	if diags.HasError() {
		t.Fatal(diags.Errors())
	}
	for _, tc := range []struct {
		name, version, proof string
		sets                 bool
		labels               types.Map
		taints               types.List
	}{
		{"reports pool sets", "v1.3.2-rc.2", "", false, nullLabels, nullTaints},
		{"later", "v1.4.0", "", false, nullLabels, nullTaints},
		{"earlier", "v1.3.1", "", false, unknownLabels, unknownTaints},
		{"undeclared", "", "", false, unknownLabels, unknownTaints},
		{"may claim", "v1.3.2-rc.2", createTokenAttribute, false, unknownLabels, unknownTaints},
		{"catalog sets", "v1.3.2-rc.2", "", true, gpuLabels, gpuTaints},
		{"catalog sets, earlier", "v1.3.1", "", true, gpuLabels, gpuTaints},
		{"catalog sets, may claim", "v1.3.2-rc.2", createTokenAttribute, true, unknownLabels, unknownTaints},
		{"catalog sets, may claim, earlier", "v1.3.1", createTokenAttribute, true, unknownLabels, unknownTaints},
		{"may claim by UID", "v1.3.2-rc.2", adoptUIDAttribute, false, unknownLabels, unknownTaints},
		{"catalog sets, may claim by UID", "v1.3.2-rc.2", adoptUIDAttribute, true, unknownLabels, unknownTaints},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := map[string]any{"id": "workers"}
			if tc.sets {
				source["labels"] = map[string]string{"accelerator": "gpu"}
				source["taints"] = []map[string]string{{"key": "gpu", "effect": "NoSchedule"}}
			}
			pool := poolMetadataCase{ref: verRef(2), source: source, wantLabels: tc.labels, wantTaints: tc.taints, reads: 1}
			pool.checkPlanAt(ctx, t, tc.version, tc.proof)
		})
	}
}

func (tc poolMetadataCase) checkPlan(ctx context.Context, t *testing.T) {
	t.Helper()
	tc.checkPlanAt(ctx, t, "", "")
}

func (tc poolMetadataCase) checkPlanAt(ctx context.Context, t *testing.T, version, proof string) {
	t.Helper()
	reads := 0
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reads++
		tc.serveCatalog(t, w, req)
	}))
	r := withMeta(&clusterResource{}, &Meta{Client: client, apiVersion: version})
	raw, schema := testValue(t, r, clusterValues(tc.ref, "", 2, ""))
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: raw, Schema: schema.Schema}}
	configured := clusterValues(tc.ref, "", 2, "")
	if proof != "" {
		configured[proof] = str("proof")
	}
	configRaw, _ := testValue(t, r, configured)
	config := tfsdk.Config{Raw: configRaw, Schema: schema.Schema}
	markClusterPoolMetadataUnknown(ctx, &resp)
	r.planCreatePoolMetadata(ctx, config, &resp)
	if !tc.wantLabels.IsUnknown() && !tc.wantTaints.IsUnknown() {
		// A second pass with known metadata needs no catalog read.
		r.planCreatePoolMetadata(ctx, config, &resp)
	}
	var got clusterNodePoolModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool).AtMapKey("workers"), &got)...)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	if reads != tc.reads {
		t.Errorf("catalog reads = %d, want %d", reads, tc.reads)
	}
	if !got.Labels.Equal(tc.wantLabels) || !got.EffectiveTaints.Equal(tc.wantTaints) || !got.Taints.IsNull() {
		t.Errorf("labels = %s, effective_taints = %s, taints = %s, want %s, %s and a null taints", got.Labels, got.EffectiveTaints, got.Taints, tc.wantLabels, tc.wantTaints)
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
