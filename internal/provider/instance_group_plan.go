package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func (r *instanceGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	defer guardPlan(ctx, r, instanceGroupTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	notePendingVPCOwner(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	refuseClusterTypeRegionMove(ctx, resp.Plan, &resp.Diagnostics, instanceGroupKind)
	checkConfiguredKeys(ctx, req, &resp.Diagnostics)
	planNoUsersWhenLeftOut(ctx, req, resp)

	if req.Plan.Raw.IsNull() {
		return
	}
	release := plannedGroupRelease(ctx, req.Config, &resp.Diagnostics)
	if req.State.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}
	planNoChangeOverUnreadAttributes(req, resp)
	planResumeWithLink(ctx, req, resp)
	replaceOnChangedKeys(ctx, req, resp)
	planSettledState(ctx, instanceGroupStates.settle, req, resp)
	r.planGroupGrowthRecovery(ctx, req, resp)
	if r.planNamedGroupShrink(ctx, req, resp, release) {
		r.planGroupPoolCounts(ctx, req, resp, nil)
		return
	}
	if resp.Diagnostics.HasError() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	r.planRetainedPoolReplacement(ctx, req, resp)
	held := r.planAddedPools(ctx, req, resp)
	r.warnDivergedPools(ctx, req, resp)
	r.planGroupPoolCounts(ctx, req, resp, held)
}

// If the group can't be read here, the apply reads it again and decides there.
func (r *instanceGroupResource) planAddedPools(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) map[string]int64 {
	planned, prior, known := groupPoolAttributes(ctx, resp.Plan, req.State)
	if !known || planned.IsNull() || planned.IsUnknown() {
		return nil
	}
	wanted := planned.Elements()
	added := addedPoolIDs(wanted, prior.Elements())
	if len(added) == 0 {
		return nil
	}
	state, target, ok := existingGroupForPoolPlan(ctx, req.State, resp.Plan, r.meta)
	if !ok {
		return nil
	}
	held, err := r.platformPools(ctx, target, state.ID.ValueString())
	if err != nil {
		tflog.Debug(ctx, "could not read the instance group's pools to plan an added pool",
			map[string]any{nameInstanceGroup: state.ID.ValueString(), nameError: redactDiagnosticText(err.Error())})
		return nil
	}
	shrink := false
	for _, id := range added {
		current, ok := held[id]
		if !ok {
			addNoPoolError(&resp.Diagnostics, state.ID.ValueString(), id, held)
			continue
		}
		if size, known := poolSize(wanted[id]); known && size < current {
			shrink = true
		}
	}
	if shrink && !resp.Diagnostics.HasError() {
		resp.RequiresReplace.Append(path.Root(nameNodePool))
	}
	return held
}

func groupPoolAttributes(ctx context.Context, plan tfsdk.Plan, state tfsdk.State) (planned, prior types.Map, known bool) {
	pools := path.Root(nameNodePool)
	if plan.GetAttribute(ctx, pools, &planned).HasError() || state.GetAttribute(ctx, pools, &prior).HasError() {
		return planned, prior, false
	}
	return planned, prior, true
}

func (r *instanceGroupResource) warnDivergedPools(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	planned, prior, known := groupPoolAttributes(ctx, resp.Plan, req.State)
	if !known {
		return
	}
	want, have, diags := groupPoolCounts(ctx, planned, prior)
	if diags.HasError() {
		return
	}
	grown, shrank := retainedPoolChanges(want, have)
	if shrank || len(grown) == 0 {
		return
	}

	state, target, ok := existingGroupForPoolPlan(ctx, req.State, resp.Plan, r.meta)
	if !ok {
		return
	}
	// Advisory only: the apply reports a failed read or a refused scale itself.
	got, answer, raw, err := r.reader(target, state.ID.ValueString())(ctx)
	if err != nil || got == nil || got.NodePools == nil {
		tflog.Debug(ctx, "could not read the instance group's pools before planning a scale",
			withRequestID(map[string]any{nameInstanceGroup: state.ID.ValueString()}, answer, raw))
		return
	}
	for _, pool := range got.PoolSizeMismatches() {
		if _, growing := grown[pool.Pool]; !growing {
			continue
		}
		resp.Diagnostics.AddAttributeWarning(path.Root(nameNodePool).AtMapKey(pool.Pool),
			fmt.Sprintf("Pool %q cannot be scaled until its desired size is corrected", pool.Pool),
			fmt.Sprintf("The platform says this pool asks for %d hosts and holds %d, usually after a scale "+
				"that could not find hosts. It refuses to scale a pool in that state (POOL_COUNT_MISMATCH), "+
				"so it requires a correction to %d, which records the held count without provisioning hosts. "+
				"The provider can correct partial growth when this state recorded the operation and verifies the "+
				"same target and settled count. For an unverified operation, confirm and send the correction "+
				"outside Terraform, run `terraform apply -refresh-only`, then plan again.", pool.Desired, pool.Held, pool.Held))
	}
}
