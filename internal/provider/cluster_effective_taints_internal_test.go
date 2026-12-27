package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// observedPool is one `node_pool` entry as state or a plan holds it, with
// the written `taints` and the platform's `effective_taints`.
func observedPool(taints, effective any) tftypes.Value {
	object := clusterPoolTFType()
	return tftypes.NewValue(object, map[string]tftypes.Value{
		"node_count":       tftypes.NewValue(tftypes.Number, 1),
		"labels":           tftypes.NewValue(object.AttributeTypes["labels"], nil),
		"taints":           tftypes.NewValue(object.AttributeTypes["taints"], taints),
		"effective_taints": tftypes.NewValue(object.AttributeTypes["effective_taints"], effective),
	})
}

func clusterRawWith(t *testing.T, pool tftypes.Value) (tftypes.Value, resource.SchemaResponse) {
	t.Helper()
	return testValue(t, &clusterResource{}, map[string]tftypes.Value{
		"id": str("c1"), "region": str("test"), "project": str("test"), "cluster_type": str(upgradeTypeRef),
		"node_pool": poolsTFValue(map[string]tftypes.Value{"workers": pool}),
	})
}

// planEffectiveTaints plans the written set as the platform will report it,
// none for written taints removed or `[]`, and leaves a pool that never
// wrote taints to what refresh, the catalog or an upgrade planned.
func TestPlanEffectiveTaints(t *testing.T) {
	ctx := context.Background()
	defaults := []tftypes.Value{taintTFValue("accelerator", nil, "NoExecute"), taintTFValue("gpu", "reserved", "NoSchedule")}
	written := []tftypes.Value{taintTFValue("dedicated", "cpu", "NoSchedule"), taintTFValue("a", "", "NoSchedule")}
	sorted := []tftypes.Value{taintTFValue("a", nil, "NoSchedule"), taintTFValue("dedicated", "cpu", "NoSchedule")}
	unknownValue := []tftypes.Value{taintTFValue("dedicated", tftypes.UnknownValue, "NoSchedule")}
	for _, tc := range []struct {
		name                string
		prior               tftypes.Value // the zero Value for a create
		configured, planned tftypes.Value
		want                any // nil for null, tftypes.UnknownValue, or the taints
	}{
		{name: "never written keeps the last read", prior: observedPool(nil, defaults),
			configured: observedPool(nil, nil), planned: observedPool(nil, defaults), want: defaults},
		{name: "never written keeps an upgrade's unknown", prior: observedPool(nil, defaults),
			configured: observedPool(nil, nil), planned: observedPool(nil, tftypes.UnknownValue), want: tftypes.UnknownValue},
		{name: "never written keeps the catalog's on create",
			configured: observedPool(nil, nil), planned: observedPool(nil, defaults), want: defaults},
		{name: "written plans the set in the platform's order", prior: observedPool(nil, defaults),
			configured: observedPool(written, nil), planned: observedPool(written, defaults), want: sorted},
		{name: "written on create", configured: observedPool(written, nil), planned: observedPool(written, tftypes.UnknownValue), want: sorted},
		{name: "written [] plans none", prior: observedPool(nil, defaults),
			configured: observedPool([]tftypes.Value{}, nil), planned: observedPool([]tftypes.Value{}, defaults)},
		{name: "removed plans none", prior: observedPool(defaults, defaults),
			configured: observedPool(nil, nil), planned: observedPool(nil, defaults)},
		{name: "released [] plans none", prior: observedPool([]tftypes.Value{}, nil),
			configured: observedPool(nil, nil), planned: observedPool(nil, nil)},
		{name: "unknown written value plans unknown", prior: observedPool(nil, defaults),
			configured: observedPool(unknownValue, nil), planned: observedPool(unknownValue, defaults), want: tftypes.UnknownValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configRaw, s := clusterRawWith(t, tc.configured)
			planRaw, _ := clusterRawWith(t, tc.planned)
			req := resource.ModifyPlanRequest{Config: tfsdk.Config{Raw: configRaw, Schema: s.Schema},
				State: tfsdk.State{Raw: tftypes.NewValue(configRaw.Type(), nil), Schema: s.Schema}}
			if tc.prior.Type() != nil {
				req.State.Raw, _ = clusterRawWith(t, tc.prior)
			}
			resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
			planEffectiveTaints(ctx, req, &resp)
			var got types.List
			resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool).AtMapKey("workers").AtName(nameEffectiveTaints), &got)...)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics.Errors())
			}
			gotRaw, err := got.ToTerraformValue(ctx)
			want := tftypes.NewValue(clusterPoolTFType().AttributeTypes["effective_taints"], tc.want)
			if err != nil || !gotRaw.Equal(want) {
				t.Errorf("effective_taints planned %s, want %s: %v", gotRaw, want, err)
			}
		})
	}
}

// Removing written taints sends the pool an empty set. A pool that never
// wrote them, or that a configuration newly names, sends nothing.
func TestConfiguredPoolWritesClearRemovedTaints(t *testing.T) {
	ctx := context.Background()
	written := []tftypes.Value{taintTFValue("dedicated", "cpu", "NoSchedule")}
	for _, tc := range []struct {
		name       string
		prior      tftypes.Value
		configured tftypes.Value
		want       *int // nil: no entry; else the number of taints sent
	}{
		{name: "removed", prior: observedPool(written, written), configured: observedPool(nil, nil), want: new(int)},
		{name: "released []", prior: observedPool([]tftypes.Value{}, nil), configured: observedPool(nil, nil), want: new(int)},
		{name: "never written", prior: observedPool(nil, written), configured: observedPool(nil, nil)},
		{name: "still written", prior: observedPool(written, written), configured: observedPool(written, nil), want: ptr(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configRaw, s := clusterRawWith(t, tc.configured)
			priorRaw, _ := clusterRawWith(t, tc.prior)
			writes, diags := configuredPoolWrites(ctx, tfsdk.Config{Raw: configRaw, Schema: s.Schema}, tfsdk.State{Raw: priorRaw, Schema: s.Schema})
			if diags.HasError() {
				t.Fatal(diags.Errors())
			}
			w, ok := writes["workers"]
			switch {
			case tc.want == nil && (ok && w.taints != nil):
				t.Errorf("sends taints %v, want none", *w.taints)
			case tc.want != nil && (!ok || w.taints == nil || len(*w.taints) != *tc.want):
				t.Errorf("sends %v, want %d taints", w.taints, *tc.want)
			}
		})
	}
	configRaw, s := clusterRawWith(t, observedPool(nil, nil))
	writes, diags := configuredPoolWrites(ctx, tfsdk.Config{Raw: configRaw, Schema: s.Schema}, tfsdk.State{Raw: tftypes.NewValue(configRaw.Type(), nil), Schema: s.Schema})
	if diags.HasError() || len(writes) != 0 {
		t.Errorf("a create sends %v, %v, want nothing for a pool without taints", writes, diags)
	}
}

// A read fills `taints` from the platform only for a pool whose state holds
// written taints, so another client's change to them is drift. A pool that
// never wrote them, or an import, reads the set into `effective_taints` alone.
func TestClusterStateFromFillsOnlyWrittenTaints(t *testing.T) {
	ctx := context.Background()
	reply := decodeInto[k0rdent.Cluster](t, `{"id":"tf-demo","nodePools":[{"id":"gpu-workers","nodeCount":2,"taints":[{"key":"changed","effect":"NoSchedule"}]}]}`)
	changed := []nodeTaintModel{taintModel("changed", "", "NoSchedule")}
	for _, tc := range []struct {
		name        string
		prior       []nodeTaintModel // nil: never written
		wantWritten bool
	}{
		{"never written", nil, false},
		{"written", []nodeTaintModel{taintModel("dedicated", "cpu", "NoSchedule")}, true},
		{"written []", []nodeTaintModel{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := testClusterPriorState()
			pool := modelPool(t, nil, tc.prior)
			pool.NodeCount = types.Int64Value(2)
			pools, diags := types.MapValueFrom(ctx, clusterNodePoolObjectType(), map[string]clusterNodePoolModel{"gpu-workers": pool})
			prior.NodePool = pools
			got, d := clusterStateFrom(ctx, reply, prior, defaultTags{})
			diags.Append(d...)
			var read map[string]clusterNodePoolModel
			diags.Append(got.NodePool.ElementsAs(ctx, &read, false)...)
			if diags.HasError() {
				t.Fatal(diags.Errors())
			}
			want, d := types.ListValueFrom(ctx, nodeTaintObjectType(), changed)
			if d.HasError() {
				t.Fatal(d.Errors())
			}
			if !read["gpu-workers"].EffectiveTaints.Equal(want) {
				t.Errorf("effective_taints = %s, want %s", read["gpu-workers"].EffectiveTaints, want)
			}
			if written := read["gpu-workers"].Taints; tc.wantWritten != !written.IsNull() || tc.wantWritten && !written.Equal(want) {
				t.Errorf("taints = %s, want the platform's set %t", written, tc.wantWritten)
			}
		})
	}
}

// A taint the platform reports with an empty value is the taint a
// configuration writes without one. A read records its value as null, as the
// plan does for the written set, so a pool that holds the written set plans
// no change to `effective_taints`.
func TestAReadRecordsAnEmptyTaintValueAsNone(t *testing.T) {
	ctx := context.Background()
	reply := decodeInto[k0rdent.Cluster](t, `{"id":"tf-demo","nodePools":[{"id":"gpu-workers","nodeCount":2,"taints":[{"key":"dedicated","value":"","effect":"NoSchedule"}]}]}`)
	written := []nodeTaintModel{taintModel("dedicated", "", "NoSchedule")}
	prior := testClusterPriorState()
	pool := modelPool(t, nil, written)
	pool.NodeCount = types.Int64Value(2)
	pools, diags := types.MapValueFrom(ctx, clusterNodePoolObjectType(), map[string]clusterNodePoolModel{"gpu-workers": pool})
	prior.NodePool = pools
	got, d := clusterStateFrom(ctx, reply, prior, defaultTags{})
	diags.Append(d...)
	var read map[string]clusterNodePoolModel
	diags.Append(got.NodePool.ElementsAs(ctx, &read, false)...)
	want, d := types.ListValueFrom(ctx, nodeTaintObjectType(), written)
	if diags.Append(d...); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if !read["gpu-workers"].EffectiveTaints.Equal(want) {
		t.Errorf("effective_taints = %s, want %s, the value null", read["gpu-workers"].EffectiveTaints, want)
	}
	if !read["gpu-workers"].Taints.Equal(want) {
		t.Errorf("taints = %s, want the written %s kept", read["gpu-workers"].Taints, want)
	}
}
