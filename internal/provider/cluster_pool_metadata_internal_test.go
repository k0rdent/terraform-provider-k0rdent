package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func taintTFValue(key string, value any, effect string) tftypes.Value {
	obj := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"key": tftypes.String, "value": tftypes.String, "effect": tftypes.String}}
	return tftypes.NewValue(obj, map[string]tftypes.Value{
		"key": str(key), "value": tftypes.NewValue(tftypes.String, value), "effect": str(effect),
	})
}

// poolTFValue is one `node_pool` entry. A nil labels or taints is left out
// of the configuration; tftypes.UnknownValue is written but not yet known.
func poolTFValue(count int, labels any, taints any) tftypes.Value {
	object := clusterPoolTFType()
	return tftypes.NewValue(object, map[string]tftypes.Value{
		"node_count": tftypes.NewValue(tftypes.Number, count),
		"labels":     tftypes.NewValue(object.AttributeTypes["labels"], labels),
		"taints":     tftypes.NewValue(object.AttributeTypes["taints"], taints),

		"effective_taints": tftypes.NewValue(object.AttributeTypes["effective_taints"], nil),
	})
}

func poolsTFValue(pools map[string]tftypes.Value) tftypes.Value {
	return tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, pools)
}

func distinctPools() tftypes.Value {
	return poolsTFValue(map[string]tftypes.Value{
		"cpu-workers": poolTFValue(3, map[string]tftypes.Value{"role": str("system")},
			[]tftypes.Value{taintTFValue("dedicated", "system", "NoSchedule")}),
		"gpu-workers": poolTFValue(2, map[string]tftypes.Value{}, []tftypes.Value{
			taintTFValue("dedicated", "gpu", "NoSchedule"), taintTFValue("example.com/startup", "", "NoSchedule"),
		}),
		"control-plane": poolTFValue(1, nil, nil),
	})
}

func clusterConfigWith(t *testing.T, pools tftypes.Value) (tfsdk.Config, clusterModel) {
	t.Helper()
	set := map[string]tftypes.Value{
		"id": str("c1"), "region": str("test"), "project": str("test"),
		"cluster_type": str(upgradeTypeRef), "node_pool": pools,
	}
	raw, s := testValue(t, &clusterResource{}, set)
	config := tfsdk.Config{Raw: raw, Schema: s.Schema}
	var plan clusterModel
	if diags := config.Get(context.Background(), &plan); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	return config, plan
}

// Each pool's create entry carries what the configuration writes and
// nothing it leaves out: `{}` and `[]` are sent as none, an empty taint value
// as no value, and a pool without the arguments takes its ClusterType's.
func TestClusterCreateBodySendsOnlyConfiguredPoolMetadata(t *testing.T) {
	config, plan := clusterConfigWith(t, distinctPools())
	var diags diag.Diagnostics
	body := clusterCreateBody(context.Background(), config, plan, &createKey{id: "c1"}, &diags)
	if diags.HasError() {
		t.Fatal(diags.Errors())
	}
	got, err := json.Marshal(body.NodePools)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"id":"control-plane","nodeCount":1},` +
		`{"id":"cpu-workers","labels":{"role":"system"},"nodeCount":3,"taints":[{"effect":"NoSchedule","key":"dedicated","value":"system"}]},` +
		`{"id":"gpu-workers","labels":{},"nodeCount":2,"taints":[{"effect":"NoSchedule","key":"dedicated","value":"gpu"},{"effect":"NoSchedule","key":"example.com/startup"}]}]`
	if string(got) != want {
		t.Fatalf("create nodePools =\n%s\nwant\n%s", got, want)
	}
}

// A configuration without the arguments sends exactly what it sent before
// they existed: counts alone.
func TestClusterCreateBodyWithoutPoolMetadataSendsCountsOnly(t *testing.T) {
	config, plan := clusterConfigWith(t, poolsTFValue(map[string]tftypes.Value{"workers": poolTFValue(2, nil, nil)}))
	var diags diag.Diagnostics
	body := clusterCreateBody(context.Background(), config, plan, &createKey{id: "c1"}, &diags)
	got, err := json.Marshal(body.NodePools)
	if err != nil || diags.HasError() {
		t.Fatal(err, diags.Errors())
	}
	if string(got) != `[{"id":"workers","nodeCount":2}]` {
		t.Fatalf("create nodePools = %s, want counts only", got)
	}
}

func livePool(id string, labels map[string]string, taints ...k0rdent.NodeTaint) cluster.Pool {
	var p cluster.Pool
	p.Id = id
	if labels != nil {
		l := k0rdent.NodeLabels(labels)
		p.Labels = &l
	}
	if taints != nil {
		p.Taints = &taints
	}
	return p
}

func taint(key, value, effect string) k0rdent.NodeTaint {
	out := k0rdent.NodeTaint{Key: key, Effect: k0rdent.NodeTaintEffect(effect)}
	if value != "" {
		out.Value = &value
	}
	return out
}

// An update entry carries only a configured field that differs from the
// pool's current set: a labels change never resends taints, so a startup
// taint a controller removed from the nodes isn't sent again for it.
func TestPoolMetadataUpdatesSendOnlyChangedConfiguredFields(t *testing.T) {
	gpuTaints := []k0rdent.NodeTaint{taint("example.com/startup", "pending", "NoSchedule"), taint("dedicated", "gpu", "NoSchedule")}
	live := cluster.Observation{NodePools: []cluster.Pool{
		livePool("cpu-workers", map[string]string{"role": "system"}),
		livePool("gpu-workers", map[string]string{"role": "gpu"}, sortedTaints(gpuTaints)...),
		livePool("other", nil),
	}}
	labels := func(m map[string]string) *k0rdent.NodeLabels { l := k0rdent.NodeLabels(m); return &l }
	for _, tc := range []struct {
		name string
		want map[string]poolMetadata
		sent string
	}{
		{"unchanged", map[string]poolMetadata{
			"cpu-workers": {labels: labels(map[string]string{"role": "system"})},
			"gpu-workers": {taints: &gpuTaints}, // in another order
		}, `null`},
		{"left out", map[string]poolMetadata{}, `null`},
		{"labels only", map[string]poolMetadata{
			"gpu-workers": {labels: labels(map[string]string{"role": "batch"}), taints: &gpuTaints},
		}, `[{"id":"gpu-workers","labels":{"role":"batch"}}]`},
		{"none is the same as empty", map[string]poolMetadata{
			"other": {labels: labels(map[string]string{}), taints: &[]k0rdent.NodeTaint{}},
		}, `null`},
		{"removed", map[string]poolMetadata{
			"cpu-workers": {labels: labels(map[string]string{})},
			"gpu-workers": {taints: &[]k0rdent.NodeTaint{taint("dedicated", "gpu", "NoSchedule")}},
		}, `[{"id":"cpu-workers","labels":{}},{"id":"gpu-workers","taints":[{"effect":"NoSchedule","key":"dedicated","value":"gpu"}]}]`},
		{"missing pool", map[string]poolMetadata{"gone": {labels: labels(map[string]string{"a": "b"})}}, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, missing := poolMetadataUpdates(tc.want, live)
			got, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.sent {
				t.Fatalf("nodePools = %s, want %s", got, tc.sent)
			}
			if _, gone := tc.want["gone"]; gone != (len(missing) == 1) {
				t.Fatalf("missing pools %v", missing)
			}
		})
	}
}

func modelPool(t *testing.T, labels map[string]string, taints []nodeTaintModel) clusterNodePoolModel {
	t.Helper()
	out := clusterNodePoolModel{NodeCount: types.Int64Value(1), Labels: types.MapNull(types.StringType), Taints: types.ListNull(nodeTaintObjectType()), EffectiveTaints: types.ListNull(nodeTaintObjectType())}
	if labels != nil {
		out.Labels = types.MapValueMust(types.StringType, labelValues(labels))
	}
	if taints != nil {
		var diags diag.Diagnostics
		out.Taints, diags = types.ListValueFrom(context.Background(), nodeTaintObjectType(), taints)
		if diags.HasError() {
			t.Fatal(diags.Errors())
		}
	}
	return out
}

func labelValues(m map[string]string) map[string]attr.Value {
	out := make(map[string]attr.Value, len(m))
	for k, v := range m {
		out[k] = types.StringValue(v)
	}
	return out
}

func taintModel(key, value, effect string) nodeTaintModel {
	out := nodeTaintModel{Key: types.StringValue(key), Value: types.StringNull(), Effect: types.StringValue(effect)}
	if value != "" {
		out.Value = types.StringValue(value)
	}
	return out
}

// A read keeps the configuration's spelling of a set the platform still
// reports, so a refresh after apply plans nothing: taints in the written
// order, `{}` and `[]` for none, and an empty value for none.
func TestSamePoolMetadataFormKeepsPriorSpelling(t *testing.T) {
	ctx := context.Background()
	sorted := []nodeTaintModel{taintModel("a", "", "NoSchedule"), taintModel("b", "x", "NoExecute")}
	written := []nodeTaintModel{taintModel("b", "x", "NoExecute"), {Key: types.StringValue("a"), Value: types.StringValue(""), Effect: types.StringValue("NoSchedule")}}
	for _, tc := range []struct {
		name                  string
		observed, prior, want clusterNodePoolModel
	}{
		{"order", modelPool(t, nil, sorted), modelPool(t, nil, written), modelPool(t, nil, written)},
		{"empty", modelPool(t, nil, nil), modelPool(t, map[string]string{}, []nodeTaintModel{}), modelPool(t, map[string]string{}, []nodeTaintModel{})},
		{"changed elsewhere", modelPool(t, map[string]string{"a": "c"}, sorted[:1]), modelPool(t, map[string]string{"a": "b"}, written),
			modelPool(t, map[string]string{"a": "c"}, sorted[:1])},
		{"none recorded", modelPool(t, map[string]string{"a": "b"}, sorted), modelPool(t, nil, nil), modelPool(t, map[string]string{"a": "b"}, sorted)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := samePoolMetadataForm(ctx, tc.observed, tc.prior)
			if !got.Labels.Equal(tc.want.Labels) || !got.Taints.Equal(tc.want.Taints) {
				t.Fatalf("got labels %s and taints %s, want %s and %s", got.Labels, got.Taints, tc.want.Labels, tc.want.Taints)
			}
		})
	}
}

func TestPoolMetadataUnsupportedVersions(t *testing.T) {
	for version, want := range map[string]bool{
		"v1.3.0": true, "1.3.1": true, "v1.3.2-rc.1": true, "v1.2.9": true,
		"v1.3.2-rc.2": false, "v1.3.2-rc.10": false, "v1.3.2": false, "v1.3.3": false, "v1.4.0-dev.3": false,
		"": false, "invalid": false, "v1.3": false,
	} {
		if got := PoolMetadataUnsupported(version); got != want {
			t.Errorf("PoolMetadataUnsupported(%q) = %t, want %t", version, got, want)
		}
	}
}

func poolMetadataAttributes(t *testing.T) (labels interface{ MapValidators() []validator.Map }, taints interface{ ListValidators() []validator.List }, nested map[string]interface{ StringValidators() []validator.String }) {
	t.Helper()
	attrs := registeredAttributes(t)
	prefix := "resource " + ResourceName(clusterResourceSuffix) + ".node_pool."
	labels, isMap := attrs[prefix+"labels"].(interface{ MapValidators() []validator.Map })
	taints, isList := attrs[prefix+"taints"].(interface{ ListValidators() []validator.List })
	nested = map[string]interface{ StringValidators() []validator.String }{}
	for _, name := range []string{"key", "value", "effect"} {
		v, isString := attrs[prefix+"taints."+name].(interface{ StringValidators() []validator.String })
		if !isString {
			t.Fatalf("node_pool.taints.%s has no string validators", name)
		}
		nested[name] = v
	}
	if !isMap || !isList {
		t.Fatal("node_pool labels and taints have no validators")
	}
	return labels, taints, nested
}

// The plan refuses the keys the platform answers 422 to, beyond the
// patterns the contract states as keywords: each key reserved on a pool's
// machines, each taint key Kubernetes or the platform's node management sets,
// and a key whose prefix runs past 253 characters, which the pattern alone
// lets through.
func TestPoolMetadataValidatorsRefuseWhatThePlatformRefuses(t *testing.T) {
	ctx := context.Background()
	labels, _, nested := poolMetadataAttributes(t)
	labelsOK := func(m map[string]string) bool {
		var resp validator.MapResponse
		for _, v := range labels.MapValidators() {
			v.ValidateMap(ctx, validator.MapRequest{Path: path.Root("labels"), ConfigValue: types.MapValueMust(types.StringType, labelValues(m))}, &resp)
		}
		return !resp.Diagnostics.HasError()
	}
	// Each part of a prefix is at most 63 characters, so only several parts
	// reach the 253 the whole prefix may hold.
	part := strings.Repeat("a", 63)
	longest := strings.Join([]string{part, part, part, strings.Repeat("a", 61)}, ".")
	for key, ok := range map[string]bool{
		"role": true, "example.com/pool": true, "node.kubernetes.io/gpu": true, "topology.kubernetes.io/zone": true,
		"node.cluster.x-k8s.io/role": true, longest + "/name": true,
		"node-role.kubernetes.io/worker": false, "cluster.x-k8s.io/owned": false, "machine-template-hash": false,
		"topology.cluster.x-k8s.io/owned": false, "ufo.mirantis.com/networkbundle": false,
		"-bad": false, strings.Repeat("a", 254) + "/name": false, longest + "aa/name": false,
	} {
		if got := labelsOK(map[string]string{key: "v"}); got != ok {
			t.Errorf("label key %q accepted = %t, want %t", key, got, ok)
		}
	}
	keyOK := func(key string) bool {
		var resp validator.StringResponse
		for _, v := range nested["key"].StringValidators() {
			v.ValidateString(ctx, validator.StringRequest{Path: path.Root("key"), ConfigValue: types.StringValue(key)}, &resp)
		}
		return !resp.Diagnostics.HasError()
	}
	for key, ok := range map[string]bool{
		"dedicated": true, "node.kubernetes.io/out-of-service": true, "node.kubernetes.io/not-ready": false,
		"node.cloudprovider.kubernetes.io/uninitialized": false, "node-role.kubernetes.io/master": false,
		"node.cluster.x-k8s.io/uninitialized": false, "node.cluster.x-k8s.io/outdated-revision": false,
	} {
		if got := keyOK(key); got != ok {
			t.Errorf("taint key %q accepted = %t, want %t", key, got, ok)
		}
	}
}

// A pool takes at most 64 labels and 32 taints, as the platform does.
func TestPoolMetadataValidatorsRefuseSetsPastThePlatformsSizes(t *testing.T) {
	ctx := context.Background()
	labels, taints, _ := poolMetadataAttributes(t)
	for _, tc := range []struct {
		count int
		ok    bool
	}{{nodeLabelsMaxProperties, true}, {nodeLabelsMaxProperties + 1, false}} {
		set := make(map[string]string, tc.count)
		for i := range tc.count {
			set[fmt.Sprintf("label-%d", i)] = "v"
		}
		var resp validator.MapResponse
		for _, v := range labels.MapValidators() {
			v.ValidateMap(ctx, validator.MapRequest{Path: path.Root("labels"), ConfigValue: types.MapValueMust(types.StringType, labelValues(set))}, &resp)
		}
		if got := !resp.Diagnostics.HasError(); got != tc.ok {
			t.Errorf("%d labels accepted = %t, want %t", tc.count, got, tc.ok)
		}
	}
	for _, tc := range []struct {
		count int
		ok    bool
	}{{k0rdent.ClusterNodePoolCreateRequestTaintsMaxItems, true}, {k0rdent.ClusterNodePoolCreateRequestTaintsMaxItems + 1, false}} {
		set := make([]nodeTaintModel, 0, tc.count)
		for i := range tc.count {
			set = append(set, taintModel(fmt.Sprintf("taint-%d", i), "", "NoSchedule"))
		}
		list, diags := types.ListValueFrom(ctx, nodeTaintObjectType(), set)
		if diags.HasError() {
			t.Fatal(diags.Errors())
		}
		var resp validator.ListResponse
		for _, v := range taints.ListValidators() {
			v.ValidateList(ctx, validator.ListRequest{Path: path.Root("taints"), ConfigValue: list}, &resp)
		}
		if got := !resp.Diagnostics.HasError(); got != tc.ok {
			t.Errorf("%d taints accepted = %t, want %t", tc.count, got, tc.ok)
		}
	}
}

// A taint the configuration writes holds a key and an effect, once each:
// the platform and Kubernetes refuse either missing or a pair repeated.
func TestWrittenTaintsNeedAKeyAndAnEffectOnce(t *testing.T) {
	ctx := context.Background()
	_, taints, nested := poolMetadataAttributes(t)
	repeated, diags := types.ListValueFrom(ctx, nodeTaintObjectType(), []nodeTaintModel{
		taintModel("a", "", "NoSchedule"), taintModel("a", "b", "NoSchedule"),
	})
	if diags.HasError() {
		t.Fatal(diags.Errors())
	}
	var resp validator.ListResponse
	for _, v := range taints.ListValidators() {
		v.ValidateList(ctx, validator.ListRequest{Path: path.Root("taints"), ConfigValue: repeated}, &resp)
	}
	if !resp.Diagnostics.HasError() {
		t.Error("two taints with one key and effect were accepted")
	}
	// Terraform refuses a written taint without a Required field, and
	// `taints` only holds taints the configuration writes.
	for name, required := range map[string]bool{"key": true, "value": false, "effect": true} {
		field, ok := nested[name].(interface{ IsRequired() bool })
		if !ok || field.IsRequired() != required {
			t.Errorf("taints.%s required = %t, want %t", name, ok && field.IsRequired(), required)
		}
	}
}

// A step that fills or forgets pool metadata in the plan leaves what the
// configuration writes as written, known or not.
func TestKeepConfiguredPoolMetadataPlansAsWritten(t *testing.T) {
	ctx := context.Background()
	config, _ := clusterConfigWith(t, poolsTFValue(map[string]tftypes.Value{
		"cpu-workers": poolTFValue(3, map[string]tftypes.Value{"role": str("system")}, nil),
		"gpu-workers": poolTFValue(2, nil, nil),
		"later":       poolTFValue(1, tftypes.UnknownValue, nil),
	}))
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan(config)}
	markClusterPoolMetadataUnknown(ctx, &resp)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameNodePool).AtMapKey("later").AtName(nameLabels), map[string]string{"from": "catalog"})...)
	keepConfiguredPoolMetadata(ctx, config, &resp)
	var pools map[string]clusterNodePoolModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodePool), &pools)...)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	if want := types.MapValueMust(types.StringType, labelValues(map[string]string{"role": "system"})); !pools["cpu-workers"].Labels.Equal(want) {
		t.Errorf("configured labels planned %s, want %s", pools["cpu-workers"].Labels, want)
	}
	if !pools["later"].Labels.IsUnknown() {
		t.Errorf("labels written but unknown planned %s, want unknown", pools["later"].Labels)
	}
	if !pools["cpu-workers"].EffectiveTaints.IsUnknown() || !pools["gpu-workers"].Labels.IsUnknown() {
		t.Errorf("fields left out were planned %s and %s, want them left to the upgrade step", pools["cpu-workers"].EffectiveTaints, pools["gpu-workers"].Labels)
	}
}

// A plan that changes only a pool's labels or taints keeps the cluster's
// total `node_count` known, since no count moves. A changed or unknown count
// and a pool that joins or leaves `node_pool` leave it for the apply to read.
func TestPlanKeepsTheNodeCountThroughAPoolSetChange(t *testing.T) {
	ctx := context.Background()
	labels := map[string]tftypes.Value{"role": str("gpu")}
	written := []tftypes.Value{taintTFValue("dedicated", "gpu", "NoSchedule")}
	unknownCount := withValues(t, poolTFValue(2, nil, nil), map[string]tftypes.Value{nameNodeCount: tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)})
	clusterWith := func(pools map[string]tftypes.Value) (tftypes.Value, resource.SchemaResponse) {
		return testValue(t, &clusterResource{}, map[string]tftypes.Value{
			"id": str("c1"), "region": str("test"), "project": str("test"), "cluster_type": str(upgradeTypeRef),
			"cluster_type_resolved": str(upgradeTypeRef), nameNodeCount: tftypes.NewValue(tftypes.Number, 2),
			nameNodePool: poolsTFValue(pools),
		})
	}
	for _, tc := range []struct {
		name    string
		planned map[string]tftypes.Value
		unknown bool
	}{
		{"labels", map[string]tftypes.Value{"workers": poolTFValue(2, labels, nil)}, false},
		{"taints", map[string]tftypes.Value{"workers": poolTFValue(2, nil, written)}, false},
		{"count", map[string]tftypes.Value{"workers": poolTFValue(3, labels, nil)}, true},
		{"unknown count", map[string]tftypes.Value{"workers": unknownCount}, true},
		{"pool joins", map[string]tftypes.Value{"workers": poolTFValue(2, nil, nil), "extra": poolTFValue(0, nil, nil)}, true},
		{"pool leaves", map[string]tftypes.Value{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateRaw, s := clusterWith(map[string]tftypes.Value{"workers": poolTFValue(2, nil, nil)})
			planRaw, _ := clusterWith(tc.planned)
			req := resource.ModifyPlanRequest{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
			resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}
			planClusterPoolReadback(ctx, req, &resp, clusterVersionIntent{})
			var total types.Int64
			resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameNodeCount), &total)...)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics.Errors())
			}
			if total.IsUnknown() != tc.unknown {
				t.Errorf("planned node_count = %s, want unknown %t", total, tc.unknown)
			}
		})
	}
}
