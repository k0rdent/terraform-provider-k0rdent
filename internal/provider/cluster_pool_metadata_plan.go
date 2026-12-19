package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"golang.org/x/mod/semver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

// keepConfiguredPoolMetadata plans each label set the configuration writes as
// written, known or not. Steps that fill a pool's labels from its ClusterType
// or mark them unknown for an upgrade cover only what the configuration leaves
// out. `taints` needs no such step: it isn't Computed, so Terraform plans it
// as configured, and planEffectiveTaints plans what the pool will report.
func keepConfiguredPoolMetadata(ctx context.Context, config tfsdk.Config, resp *resource.ModifyPlanResponse) {
	var configured, planned types.Map
	root := path.Root(nameNodePool)
	if config.Raw.IsNull() || resp.Plan.Raw.IsNull() ||
		config.GetAttribute(ctx, root, &configured).HasError() || resp.Plan.GetAttribute(ctx, root, &planned).HasError() {
		return
	}
	plannedPools := planned.Elements()
	for id, value := range configured.Elements() {
		pool, ok := value.(types.Object)
		plannedPool, isPlanned := plannedPools[id].(types.Object)
		if !ok || !isPlanned || !hasKnownValue(pool) || !hasKnownValue(plannedPool) {
			continue
		}
		written, now := pool.Attributes(), plannedPool.Attributes()
		for _, name := range []string{nameLabels, nameTaints} {
			if !written[name].IsNull() && !written[name].Equal(now[name]) {
				resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, root.AtMapKey(id).AtName(name), written[name])...)
			}
		}
	}
}

// planConfiguredPoolMetadata keeps the configured sets in the plan, and
// refuses at plan the labels and taints the platform would refuse at apply.
// A replacement is checked as the create it is, against its new ClusterType.
// An adopt-only apply sends nothing and records its plan, so that plan keeps
// each pool's sets as the last read recorded them.
func (r *clusterResource) planConfiguredPoolMetadata(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Diagnostics.HasError() || req.Config.Raw.IsNull() || resp.Plan.Raw.IsNull() || isAdoptOnly(ctx, req.Config) {
		return
	}
	keepConfiguredPoolMetadata(ctx, req.Config, resp)
	planEffectiveTaints(ctx, req, resp)
	creating := req.State.Raw.IsNull() || replacesCluster(ctx, req, resp)
	sent := plannedPoolMetadataWrites(ctx, req, creating)
	if len(sent) == 0 {
		return
	}
	if r.meta != nil && PoolMetadataUnsupported(r.meta.apiVersion) {
		for _, id := range sortedKeys(sent) {
			resp.Diagnostics.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), "This API version can't set node pool labels or taints",
				fmt.Sprintf("`api_version` is %s. Setting a pool's labels or taints needs API v1.3.2-rc.2 or later. "+
					"Leave `labels` and `taints` out of `node_pool[%q]`, or set `api_version` to the deployed version if it's later.",
					r.meta.apiVersion, id))
		}
		return
	}
	r.refuseInvalidPoolMetadata(ctx, req, resp, sent, creating)
}

// replacesCluster reports a plan that replaces the cluster: for another
// ClusterType, which ModifyPlan doesn't see as the attribute's replacement,
// or for any attribute that requires one, such as its ID.
func replacesCluster(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	var planned, stored types.String
	if !req.Plan.GetAttribute(ctx, path.Root(nameClusterType), &planned).HasError() &&
		!req.State.GetAttribute(ctx, path.Root(nameClusterType), &stored).HasError() &&
		destructiveTypeChange(planned, stored, storedResolvedRef(ctx, req.State)) {
		return true
	}
	replacements, _ := plannedReplacements(ctx, req, resp)
	return len(replacements) != 0
}

// fieldsSet is which of a pool's `labels` and `taints` a configuration sets.
type fieldsSet struct {
	labels, taints bool
}

// configuredFields is, by pool, the fields the configuration sets, including
// one whose value resolves during apply. Only a null field is left out.
func configuredFields(ctx context.Context, config tfsdk.Config) map[string]fieldsSet {
	var pools types.Map
	if config.Raw.Type() == nil || config.Raw.IsNull() || config.GetAttribute(ctx, path.Root(nameNodePool), &pools).HasError() {
		return nil
	}
	out := map[string]fieldsSet{}
	for id, value := range pools.Elements() {
		if pool, ok := value.(types.Object); ok && hasKnownValue(pool) {
			attrs := pool.Attributes()
			out[id] = fieldsSet{labels: !attrs[nameLabels].IsNull(), taints: !attrs[nameTaints].IsNull()}
		}
	}
	return out
}

// PoolMetadataUnsupported reports an API version known to predate settable
// pool labels and taints, which v1.3.2-rc.2 added. An unknown version is
// left to the platform.
func PoolMetadataUnsupported(version string) bool {
	v := deployedAPIVersion(version)
	return v != "" && semver.Compare(semver.MajorMinor(v), "v1.3") <= 0 && semver.Compare(v, "v1.3.2-rc.2") < 0
}

// apiReportsPoolMetadata reports a declared API version that reports pool
// labels and taints and keeps them through an upgrade: v1.3.2-rc.2 or later.
func apiReportsPoolMetadata(version string) bool {
	return deployedAPIVersion(version) != "" && !PoolMetadataUnsupported(version)
}

// plannedPoolMetadataWrites is the configured labels and taints the apply
// would send: every one on a create, and on an update those that differ from
// the last refresh.
func plannedPoolMetadataWrites(ctx context.Context, req resource.ModifyPlanRequest, creating bool) map[string]poolMetadata {
	if creating {
		configured, _ := configuredPoolMetadata(ctx, req.Config)
		return configured
	}
	configured, diags := configuredPoolWrites(ctx, req.Config, req.State)
	if diags.HasError() || len(configured) == 0 {
		return configured
	}
	var prior types.Map
	if req.State.GetAttribute(ctx, path.Root(nameNodePool), &prior).HasError() {
		return configured
	}
	recorded := prior.Elements()
	for id, want := range configured {
		if have, ok := recordedPoolMetadata(ctx, recorded[id]); ok {
			want = want.without(have)
		}
		if want.labels == nil && want.taints == nil {
			delete(configured, id)
		} else {
			configured[id] = want
		}
	}
	return configured
}

// refuseKeptReservedKeys refuses an update that sends one of a pool's sets
// and leaves out the other while the pool's current one carries a key its
// machines reserve: the platform refuses that until the request replaces it.
// Such a set comes from a ClusterType stored before those keys were refused.
// A field the configuration sets to a value that resolves during apply isn't
// left out.
func refuseKeptReservedKeys(ctx context.Context, state tfsdk.State, sent map[string]poolMetadata, written map[string]fieldsSet, diags *diag.Diagnostics) {
	var prior types.Map
	if state.GetAttribute(ctx, path.Root(nameNodePool), &prior).HasError() {
		return
	}
	for _, id := range sortedKeys(sent) {
		have, ok := recordedPoolMetadata(ctx, prior.Elements()[id])
		if !ok {
			continue
		}
		if sent[id].labels != nil || written[id].labels {
			have.labels = nil
		}
		if sent[id].taints != nil || written[id].taints {
			have.taints = nil
		}
		if field, key := reservedKeyIn(have); field != "" {
			addKeptReservedKeyError(diags, id, field, key, "current")
		}
	}
}

func addKeptReservedKeyError(diags *diag.Diagnostics, id, field, key, whose string) {
	empty := "{}"
	if field == nameTaints {
		empty = "[]"
	}
	diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), "The pool keeps a reserved key",
		fmt.Sprintf("The pool's %s %s carry `%s`, a key reserved on the pool's machines, and this configuration sets the pool's other field "+
			"but leaves out `%s`. The platform refuses that. Set `%s` for this pool to replace them, or `%s = %s` to remove them.",
			whose, field, key, field, field, field, empty))
}

// recordedPoolMetadata is a pool's sets as state records them, with null as
// none. ok is false when state holds no known pool to compare with.
func recordedPoolMetadata(ctx context.Context, recorded attr.Value) (poolMetadata, bool) {
	pool, ok := recorded.(types.Object)
	if !ok || !hasKnownValue(pool) {
		return poolMetadata{}, false
	}
	attrs := pool.Attributes()
	labels, isMap := attrs[nameLabels].(types.Map)
	taints, isList := attrs[nameEffectiveTaints].(types.List)
	if !isMap || !isList {
		return poolMetadata{}, false
	}
	have, diags := poolMetadataOf(ctx, map[string]attr.Value{nameLabels: nullToEmptyMap(labels), nameTaints: nullToEmptyList(taints)})
	return have, !diags.HasError()
}

func (want poolMetadata) without(have poolMetadata) poolMetadata {
	if want.labels != nil && have.labels != nil && sameLabels(want.labels, have.labels) {
		want.labels = nil
	}
	if want.taints != nil && have.taints != nil && sameTaints(want.taints, have.taints) {
		want.taints = nil
	}
	return want
}

// refuseInvalidPoolMetadata checks for reserved keys kept by an update and
// checks planned writes against the ClusterType. Only Kubernetes worker pools
// take non-empty sets. A create or replacement checks defaults for reserved
// keys in its own ClusterType. An update checks the bound ClusterType and
// refuses sets for pools added by the upgrade unless they match their defaults.
func (r *clusterResource) refuseInvalidPoolMetadata(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
	sent map[string]poolMetadata, creating bool) {
	written := configuredFields(ctx, req.Config)
	if !creating {
		refuseKeptReservedKeys(ctx, req.State, sent, written, &resp.Diagnostics)
	}
	region, ref, planned, upgrade := plannedPoolCatalogRef(ctx, req, resp, creating)
	source, ok := readKnownPoolCatalog(ctx, r.meta, region, ref, &resp.Diagnostics)
	if !ok {
		return
	}
	pools := make(map[string]template.ClusterTypeNodePool, len(source.snapshot.NodePools))
	for _, pool := range source.snapshot.NodePools {
		pools[pool.Id] = pool
	}
	for _, id := range sortedKeys(sent) {
		m := sent[id]
		pool, listed := pools[id]
		nonEmpty := len(derefMap(m.labels))+len(derefOrNil(m.taints)) > 0
		at := path.Root(nameNodePool).AtMapKey(id)
		switch {
		case !listed && upgrade && !r.atIntroducedDefaults(ctx, region.ValueString(), ref.ValueString(), planned.ValueString(), id, m):
			addIntroducedPoolMetadataError(&resp.Diagnostics, id)
		case !listed:
		case nonEmpty && source.snapshot.K8s == nil:
			resp.Diagnostics.AddAttributeError(at, "Labels and taints need a Kubernetes ClusterType",
				"The ClusterType has no Kubernetes configuration, so its pools' nodes take no labels or taints. "+
					"Leave `labels` and `taints` out of this pool, or set them to `{}` and `[]`.")
		case nonEmpty && pool.Role != k0rdent.NodePoolRoleWorker:
			resp.Diagnostics.AddAttributeError(at, "Labels and taints need a worker pool",
				fmt.Sprintf("The ClusterType lists `%s` as a `%s` pool. Only a worker pool's nodes take labels and taints. "+
					"Leave `labels` and `taints` out of this pool, or set them to `{}` and `[]`.", id, pool.Role))
		case creating:
			refuseInheritedReservedKey(&resp.Diagnostics, id, pool, m, written[id])
		}
	}
}

func readKnownPoolCatalog(ctx context.Context, meta *Meta, region, ref types.String, diags *diag.Diagnostics) (poolCatalog, bool) {
	if diags.HasError() || !hasKnownValue(region) || !hasKnownValue(ref) {
		return poolCatalog{}, false
	}
	return readPoolCatalog(ctx, meta, region, ref)
}

func plannedPoolCatalogRef(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, creating bool) (region, ref, planned types.String, upgrade bool) {
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameRegion), &region)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameClusterType), &planned)...)
	ref = planned
	if !creating {
		var bound, state types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("cluster_type_resolved"), &bound)...)
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("state"), &state)...)
		if bound.ValueString() != "" {
			ref = bound
		}
		change, _ := classifyRefChange(planned.ValueString(), ref.ValueString(), k0rdent.ClusterState(state.ValueString()))
		upgrade = change == refUpgrade || change == refRefused
	}
	return region, ref, planned, upgrade
}

// atIntroducedDefaults reports sets for a pool an upgrade adds that the pool
// already gets: those of the first version on the way whose catalog lists
// it. The pool materializes there and keeps its sets through later steps, so
// the sets need no write. It's false when the route can't be read.
func (r *clusterResource) atIntroducedDefaults(ctx context.Context, region, bound, target, id string, m poolMetadata) bool {
	var diags diag.Diagnostics
	pool, introduced, ok := r.introducedPool(ctx, region, bound, target, id, &diags)
	return ok && introduced && m.matches(pool)
}

// introducedPool is pool id as the upgrade from bound to target first gives
// it to the cluster: from the first version on the way whose catalog lists
// it. introduced is false when the bound version already lists the pool, so
// the cluster has it. ok is false when the route can't be read.
func (r *clusterResource) introducedPool(ctx context.Context, region, bound, target, id string, diags *diag.Diagnostics) (pool template.ClusterTypeNodePool, introduced, ok bool) {
	if r == nil || r.meta == nil || r.meta.Client == nil {
		return pool, false, false
	}
	rt, _, read := r.route(ctx, region, bound, target, diags)
	if !read || len(rt.catalogs) == 0 {
		return pool, false, false
	}
	pool, at, found := rt.firstListing(id)
	return pool, found && at > 0, found
}

func (want poolMetadata) matches(pool template.ClusterTypeNodePool) bool {
	return (want.labels == nil || sameLabels(want.labels, pool.Labels)) && (want.taints == nil || sameTaints(want.taints, pool.Taints))
}

// addIntroducedPoolMetadataError refuses labels or taints for a pool the
// cluster gets only from an upgrade. The upgrade request carries no pool
// sets and a nodePools update names only pools the cluster has, so the
// pool's first nodes would join without them.
func addIntroducedPoolMetadataError(diags *diag.Diagnostics, id string) {
	diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), "Labels and taints can't be set on a pool the upgrade adds",
		fmt.Sprintf("The cluster has no `%s` pool until this ClusterType upgrade adds it. The upgrade can't carry the pool's labels or taints, "+
			"so its first nodes would join with the new ClusterType's defaults instead. Apply the upgrade with `labels` and `taints` "+
			"left out of `node_pool[%q]` or equal to those defaults, then set them in a later apply.", id, id))
}

// refuseInheritedReservedKey refuses a create that sets one of a pool's sets
// and leaves the other to a ClusterType default carrying a reserved key. A
// field set to a value that resolves during apply isn't left out.
func refuseInheritedReservedKey(diags *diag.Diagnostics, id string, pool template.ClusterTypeNodePool, m poolMetadata, written fieldsSet) {
	var inherited poolMetadata
	if m.labels == nil && !written.labels && pool.Labels != nil {
		inherited.labels = pool.Labels
	}
	if m.taints == nil && !written.taints && pool.Taints != nil {
		inherited.taints = pool.Taints
	}
	if field, key := reservedKeyIn(inherited); field != "" {
		addKeptReservedKeyError(diags, id, field, key, "ClusterType's default")
	}
}
