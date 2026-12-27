package provider

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// poolMetadata is what a configuration sets for one pool's labels and
// taints. A nil field is one the configuration leaves out: the provider
// never sends it, so the platform keeps whatever set the pool has.
type poolMetadata struct {
	labels *k0rdent.NodeLabels
	taints *[]k0rdent.NodeTaint
}

// configuredPoolMetadata reads the labels and taints the configuration sets,
// by pool. The platform replaces a pool's set as a whole, so each field set
// here is owned whole, and each field left out is never sent.
func configuredPoolMetadata(ctx context.Context, config tfsdk.Config) (map[string]poolMetadata, diag.Diagnostics) {
	var pools types.Map
	if config.Raw.IsNull() {
		return nil, nil
	}
	diags := config.GetAttribute(ctx, path.Root(nameNodePool), &pools)
	if diags.HasError() || pools.IsNull() || pools.IsUnknown() {
		return nil, diags
	}
	out := map[string]poolMetadata{}
	for id, value := range pools.Elements() {
		pool, ok := value.(types.Object)
		if !ok || !hasKnownValue(pool) {
			continue
		}
		want, d := poolMetadataOf(ctx, pool.Attributes())
		diags.Append(d...)
		if want.labels != nil || want.taints != nil {
			out[id] = want
		}
	}
	return out, diags
}

func knownThrough(ctx context.Context, v attr.Value) bool {
	tf, err := v.ToTerraformValue(ctx)
	return err == nil && tf.IsFullyKnown()
}

func poolMetadataOf(ctx context.Context, attrs map[string]attr.Value) (poolMetadata, diag.Diagnostics) {
	var out poolMetadata
	var diags diag.Diagnostics
	if labels, ok := attrs[nameLabels].(types.Map); ok && hasKnownValue(labels) && knownThrough(ctx, labels) {
		m := k0rdent.NodeLabels{}
		diags.Append(labels.ElementsAs(ctx, (*map[string]string)(&m), false)...)
		out.labels = &m
	}
	if list, ok := attrs[nameTaints].(types.List); ok && hasKnownValue(list) && knownThrough(ctx, list) {
		var taints []nodeTaintModel
		diags.Append(list.ElementsAs(ctx, &taints, false)...)
		sent := make([]k0rdent.NodeTaint, 0, len(taints))
		for _, taint := range taints {
			sent = append(sent, taint.request())
		}
		out.taints = &sent
	}
	return out, diags
}

// request is the taint as sent. An empty value is the same taint as one with
// none, so it's left out.
func (t nodeTaintModel) request() k0rdent.NodeTaint {
	out := k0rdent.NodeTaint{Key: t.Key.ValueString(), Effect: k0rdent.NodeTaintEffect(t.Effect.ValueString())}
	if v := t.Value.ValueString(); v != "" {
		out.Value = &v
	}
	return out
}

// sameLabels compares two label sets. None and an empty set are the same.
func sameLabels(a, b *k0rdent.NodeLabels) bool {
	return maps.Equal(derefMap(a), derefMap(b))
}

func derefMap(m *k0rdent.NodeLabels) map[string]string {
	if m == nil {
		return nil
	}
	return *m
}

// sameTaints compares two taint sets regardless of order. The platform
// answers them sorted by key and effect.
func sameTaints(a, b *[]k0rdent.NodeTaint) bool {
	x, y := sortedTaints(derefOrNil(a)), sortedTaints(derefOrNil(b))
	return slices.EqualFunc(x, y, func(p, q k0rdent.NodeTaint) bool {
		return p.Key == q.Key && p.Effect == q.Effect && deref(p.Value) == deref(q.Value)
	})
}

func sortedTaints(taints []k0rdent.NodeTaint) []k0rdent.NodeTaint {
	out := slices.Clone(taints)
	slices.SortFunc(out, func(a, b k0rdent.NodeTaint) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.Effect, b.Effect))
	})
	return out
}

func (want poolMetadata) changes(id string, live cluster.Pool) (k0rdent.ClusterNodePoolUpdate, bool) {
	entry := k0rdent.ClusterNodePoolUpdate{Id: id}
	if want.labels != nil && !sameLabels(want.labels, live.Labels) {
		entry.Labels = want.labels
	}
	if want.taints != nil && !sameTaints(want.taints, live.Taints) {
		entry.Taints = want.taints
	}
	return entry, entry.Labels != nil || entry.Taints != nil
}

// changedSince names the fields entry would send whose live set is neither
// base, the set the plan saw, nor the one entry sends: another client changed
// them after the plan. A nil base field has no recorded set to compare with.
func changedSince(base poolMetadata, entry k0rdent.ClusterNodePoolUpdate, live cluster.Pool) []string {
	var out []string
	if entry.Labels != nil && base.labels != nil && !sameLabels(base.labels, live.Labels) && !sameLabels(entry.Labels, live.Labels) {
		out = append(out, nameLabels)
	}
	if entry.Taints != nil && base.taints != nil && !sameTaints(base.taints, live.Taints) && !sameTaints(entry.Taints, live.Taints) {
		out = append(out, nameTaints)
	}
	return out
}

func livePools(live cluster.Observation) map[string]cluster.Pool {
	pools := make(map[string]cluster.Pool, len(live.NodePools))
	for _, p := range live.NodePools {
		pools[p.Id] = p
	}
	return pools
}

func poolMetadataUpdates(want map[string]poolMetadata, live cluster.Observation) (out []k0rdent.ClusterNodePoolUpdate, missing []string) {
	pools := livePools(live)
	for _, id := range sortedKeys(want) {
		pool, found := pools[id]
		if !found {
			missing = append(missing, fmt.Sprintf("%q", id))
			continue
		}
		if entry, changed := want[id].changes(id, pool); changed {
			out = append(out, entry)
		}
	}
	return out, missing
}

func poolIDs(entries []k0rdent.ClusterNodePoolUpdate) string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, fmt.Sprintf("%q", e.Id))
	}
	return strings.Join(ids, ", ")
}

// samePoolMetadataForm keeps prior's spelling of a set the platform still
// reports: the order of its taints, and `{}` or `[]` for none. The platform
// answers taints sorted and leaves out an empty set.
func samePoolMetadataForm(ctx context.Context, observed, prior clusterNodePoolModel) clusterNodePoolModel {
	if hasKnownValue(prior.Labels) && knownThrough(ctx, prior.Labels) && !observed.Labels.IsUnknown() {
		was, d1 := poolMetadataOf(ctx, map[string]attr.Value{nameLabels: prior.Labels})
		now, d2 := poolMetadataOf(ctx, map[string]attr.Value{nameLabels: nullToEmptyMap(observed.Labels)})
		if !d1.HasError() && !d2.HasError() && sameLabels(was.labels, now.labels) {
			observed.Labels = prior.Labels
		}
	}
	if hasKnownValue(prior.Taints) && knownThrough(ctx, prior.Taints) && !observed.Taints.IsUnknown() {
		was, d1 := poolMetadataOf(ctx, map[string]attr.Value{nameTaints: prior.Taints})
		now, d2 := poolMetadataOf(ctx, map[string]attr.Value{nameTaints: nullToEmptyList(observed.Taints)})
		if !d1.HasError() && !d2.HasError() && sameTaints(was.taints, now.taints) {
			observed.Taints = prior.Taints
		}
	}
	return observed
}

func nullToEmptyMap(m types.Map) types.Map {
	if m.IsNull() {
		return types.MapValueMust(types.StringType, map[string]attr.Value{})
	}
	return m
}

func nullToEmptyList(l types.List) types.List {
	if l.IsNull() {
		return types.ListValueMust(nodeTaintObjectType(), nil)
	}
	return l
}

// createPoolMetadata adds the configured labels and taints to the create's
// pool entries. A field the configuration leaves out isn't sent, so the
// pool takes its ClusterType's default.
func createPoolMetadata(overrides []k0rdent.ClusterNodePoolCreateRequest, want map[string]poolMetadata) {
	for i := range overrides {
		if m, ok := want[overrides[i].Id]; ok {
			overrides[i].Labels, overrides[i].Taints = m.labels, m.taints
		}
	}
}

func createdPoolMetadata(body k0rdent.ClusterCreateRequest) map[string]poolMetadata {
	out := map[string]poolMetadata{}
	for _, p := range derefOrNil(body.NodePools) {
		if p.Labels != nil || p.Taints != nil {
			out[p.Id] = poolMetadata{labels: p.Labels, taints: p.Taints}
		}
	}
	return out
}
