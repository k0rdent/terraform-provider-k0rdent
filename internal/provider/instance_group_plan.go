package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func (r *instanceGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer settleRow(ctx, r.meta, req, resp)
	rememberChangedPoolCounts(ctx, req, resp, "size", nil)
	defer func() { r.names().plan(ctx, req, resp, guardPlan(ctx, r, instanceGroupTenantState, req, resp)) }()
	modifyScopePlan(ctx, r.meta, req, resp)
	warnLateReplacementPoolCounts(ctx, req, resp, "size")
	refuseForcedPoolCounts(ctx, r.meta, req, resp, "size")
	notePendingVPCOwner(ctx, r.meta, req, resp)
	made, _ := groupCreateKey.get(ctx, req.Private)
	kept := made.Failed && r.keepsRefusedGroupCreate(ctx, req, resp)
	if !kept {
		planFailedCreate(ctx, req, resp, instanceGroupKind, made.Failed)
	}
	planOneAddress(ctx, req, resp, r.meta, projectScoped(instanceGroupResourceSuffix))
	if resp.Diagnostics.HasError() {
		return
	}
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, instanceGroupKind)
	checkConfiguredKeys(ctx, req, &resp.Diagnostics)
	planNoUsersWhenLeftOut(ctx, req, resp)

	if req.Plan.Raw.IsNull() {
		return
	}
	var refused diag.Diagnostics
	release := plannedGroupRelease(ctx, req.Config, &refused)
	if !req.State.Raw.IsNull() {
		refused = explained(refused, refusedDestroyAdvice)
	}
	resp.Diagnostics.Append(refused...)
	if req.State.Raw.IsNull() || resp.Diagnostics.HasError() || kept {
		return
	}
	defer planStillFailed(ctx, instanceGroupKind, "", req, resp)
	if !replacesFailed(ctx, resp.Private) {
		planNoChangeOverUnreadAttributes(req, resp)
	}
	planResumeWithLink(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)
	planSettledState(ctx, instanceGroupStates.settle, req, resp)
	if r.planGroupRelease(ctx, req, resp, release) {
		r.planGroupPoolCounts(ctx, req, resp, nil)
		return
	}
	if resp.Diagnostics.HasError() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	r.planRetainedPoolReplacement(ctx, req, resp)
	if held, found := r.planAddedPools(ctx, req, resp); found.HasError() {
		refuseAtApply(ctx, instanceGroupKind, req, resp, found)
	} else {
		r.planGroupPoolCounts(ctx, req, resp, held)
	}
}

// If the group can't be read here, the apply reads it again and decides there.
func (r *instanceGroupResource) planAddedPools(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (held map[string]int64, found diag.Diagnostics) {
	planned, prior, known := groupPoolAttributes(ctx, resp.Plan, req.State)
	if !known || planned.IsNull() || planned.IsUnknown() {
		return nil, nil
	}
	wanted := planned.Elements()
	added := addedPoolIDs(wanted, prior.Elements())
	if len(added) == 0 {
		return nil, nil
	}
	state, target, ok := existingGroupForPoolPlan(ctx, req, resp.Plan, r.meta)
	if !ok {
		return nil, nil
	}
	held, err := r.platformPools(ctx, target, state.ID.ValueString())
	if err != nil {
		tflog.Debug(ctx, "could not read the instance group's pools to plan an added pool",
			map[string]any{nameInstanceGroup: state.ID.ValueString(), nameError: redactDiagnosticText(err.Error())})
		return nil, nil
	}
	shrink := false
	for _, id := range added {
		current, ok := held[id]
		if !ok {
			addNoPoolError(&found, state.ID.ValueString(), id, held)
			continue
		}
		if size, known := poolSize(wanted[id]); known && size < current {
			shrink = true
		}
	}
	if shrink && !found.HasError() {
		resp.RequiresReplace.Append(path.Root(nameNodePool))
	}
	return held, found
}

func groupPoolAttributes(ctx context.Context, plan tfsdk.Plan, state tfsdk.State) (planned, prior types.Map, known bool) {
	pools := path.Root(nameNodePool)
	if plan.GetAttribute(ctx, pools, &planned).HasError() || state.GetAttribute(ctx, pools, &prior).HasError() {
		return planned, prior, false
	}
	return planned, prior, true
}
