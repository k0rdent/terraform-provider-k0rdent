package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// admitInPlace makes the plan's checks of an in-place change again, also for
// values that weren't known then. It runs before the update's first write.
func (u *clusterUpdate) admitInPlace(ctx context.Context) bool {
	if u.claim != nil {
		return u.admitClaimedCounts(ctx)
	}
	if u.req.Config.Raw.Type() == nil || u.req.Config.Raw.IsNull() {
		return true
	}
	req := resource.ModifyPlanRequest{Config: u.req.Config, Plan: u.req.Plan, State: u.req.State, Private: u.req.Private}
	planned := resource.ModifyPlanResponse{Plan: u.req.Plan}
	var found diag.Diagnostics
	refuseReservedKeys(ctx, req.Config, &found)
	sent := plannedPoolMetadataWrites(ctx, req, false)
	u.refusePoolCounts(ctx, changedClusterPoolCounts(ctx, req, &planned), len(sent) != 0, &found)
	if len(sent) != 0 {
		u.r.refuseInvalidPoolMetadata(ctx, req, &planned, sent, false, false, &found)
	}
	found.Append(planned.Diagnostics...)
	if u.record.failed() && u.prior.State.ValueString() == failedState && u.plan.OnFailed.ValueString() != failedKept {
		found.Append(u.r.createRefusals(ctx, u.req.Plan, u.req.Config)...)
	}
	u.resp.Diagnostics.Append(explained(found, "This apply sent nothing that changes the cluster.")...)
	return !found.HasError()
}

// admitClaimedCounts checks the counts a takeover would change. Create has
// checked the labels and taints.
func (u *clusterUpdate) admitClaimedCounts(ctx context.Context) bool {
	changed, found := clusterPoolSizes(ctx, u.plan.NodePool)
	for id, count := range u.claimedCounts {
		if want, planned := changed[id]; planned && want == count {
			delete(changed, id)
		}
	}
	u.refusePoolCounts(ctx, changed, false, &found)
	u.resp.Diagnostics.Append(explained(found, "Nothing was sent to the cluster.")...)
	return !found.HasError()
}

// refusePoolCounts checks the changed counts against the version the cluster
// ends on.
func (u *clusterUpdate) refusePoolCounts(ctx context.Context, changed map[string]int64, changesPoolSets bool, found *diag.Diagnostics) {
	if len(changed) == 0 {
		return
	}
	ends := boundRef(u.state)
	want := u.plan.ClusterType.ValueString()
	upgrades := classifiedAsUpgrade(want, ends)
	if upgrades {
		ends = want
	}
	_, metadata, _ := u.metadataPatch(ctx)
	requireBounds := upgrades || metadata || changesPoolSets || u.changesSecurityGroups() ||
		storageRaised(u.plan, u.state) || u.scalesInBothDirections(changed)
	found.Append(refusePoolBounds(ctx, u.r.meta, u.h.target.region, ends, poolResizeCounts{want: changed}, nameNodeCount, requireBounds)...)
}

// A single scale request can leave bounds validation to the platform.
func (u *clusterUpdate) scalesInBothDirections(changed map[string]int64) bool {
	var grows, shrinks bool
	for id, desired := range changed {
		current, reported := u.confirmedPoolCounts[id]
		grows = grows || !reported || desired > current
		shrinks = shrinks || reported && desired < current
	}
	return grows && shrinks
}

func classifiedAsUpgrade(want, bound string) bool {
	change, _ := classifyRefChange(want, bound, "")
	return change == refUpgrade
}

// createRefusals is what the platform would refuse in a create with this
// configuration.
func (r *clusterResource) createRefusals(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) diag.Diagnostics {
	found := r.createSetRefusals(ctx, plan, config)
	poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: nameNodeCount}.checkCreatePoolCounts(ctx, "", &found)
	return found
}

// createSetRefusals leaves out the pool counts. A takeover may keep a count
// that a new cluster couldn't have.
func (r *clusterResource) createSetRefusals(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) (found diag.Diagnostics) {
	if config.Raw.Type() == nil || config.Raw.IsNull() {
		return nil
	}
	refuseReservedKeys(ctx, config, &found)
	sent, _ := configuredPoolMetadata(ctx, config)
	var region, ref types.String
	if len(sent) == 0 || plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() || plan.GetAttribute(ctx, path.Root(nameClusterType), &ref).HasError() {
		return found
	}
	source, ok := readPoolCatalog(ctx, r.meta, region, ref)
	if !ok {
		return found
	}
	written := configuredFields(ctx, config)
	for _, pool := range source.snapshot.NodePools {
		if m, set := sent[pool.Id]; set {
			refusePoolSets(source.snapshot, pool, m, written[pool.Id], true, &found)
		}
	}
	return found
}

// keepsFailedCreate plans no replacement of a failed create if the new create
// can't work. The plan shows an update, which refuses it and deletes nothing.
// So `terraform destroy` can plan, and create_before_destroy deposes nothing.
func (r *clusterResource) keepsFailedCreate(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	replacements, known := plannedReplacements(ctx, req, resp)
	if !known || len(replacements) != 0 {
		return false
	}
	found := r.createRefusals(ctx, resp.Plan, req.Config)
	if !found.HasError() {
		return false
	}
	refuseAtApply(ctx, nameCluster, req, resp, found)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	return true
}

func (r *clusterResource) warnRefusedResumeEdit(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	found := r.createRefusals(ctx, resp.Plan, req.Config)
	appendAsWarnings(&resp.Diagnostics, explained(found,
		"If apply tries to recover this failed cluster, it refuses the edit before changing the cluster."+dependentsGoFirst(nameCluster)))
}

// planLoweredCeiling checks an update. A replacement starts at the new value.
func planLoweredCeiling(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	at := path.Root("storage_ceiling_gib")
	var from, to types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &from)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, at, &to)...)
	if resp.Diagnostics.HasError() || !lowered(from, to) || replacesCluster(ctx, req, resp) {
		return
	}
	var found diag.Diagnostics
	addLoweredCeilingError(&found, from.ValueInt64(), to.ValueInt64())
	refuseAtApply(ctx, nameCluster, req, resp, found)
}
