package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (u groupUpdate) updateGroupSizeAndMetadata() (bool, bool) {
	ctx, resp := u.ctx, u.resp
	current := u.observed.observedGroup
	if receipt, ok := groupShrinkKey.get(ctx, resp.Private); ok {
		return u.applyGroupReleaseAndMetadata(current, receipt)
	}
	scale, current, recovering := u.prepareGroupGrowth(current)
	if resp.Diagnostics.HasError() {
		return false, false
	}

	var synchronous, leftFailed bool
	if !recovering {
		synchronous, leftFailed = u.patchMetadataBeforeGrowth(current, scale.targets, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return synchronous, leftFailed
	}
	if scale.targets.Len() != 0 {
		if !recovering {
			if err := u.snapshotGroupBeforeGrowth(current, &scale); err != nil {
				addWaitError(&resp.Diagnostics, "Could not read the instance group before growing it", err)
				return false, false
			}
		}
		u.group.applyGroupGrowth(ctx, u.plan, scale, resp)
		synchronous = false
	} else if u.changed && !leftFailed && !synchronous {
		_, settled := u.group.settleAfterChange(ctx, scale)
		resp.Diagnostics.Append(settled...)
	}
	if recovering && !resp.Diagnostics.HasError() {
		return u.patchGroupMetadata(&resp.Diagnostics)
	}
	return synchronous, leftFailed
}

func (u groupUpdate) applyGroupReleaseAndMetadata(current *instancegroup.Group, receipt groupShrinkReceipt) (bool, bool) {
	ctx, resp := u.ctx, u.resp
	if _, pending := groupGrowthKey.get(ctx, resp.Private); pending {
		addGroupGrowthRefusal(&resp.Diagnostics, errors.New("finish the recorded growth before requesting a named release"))
		return false, false
	}
	if err := u.group.applyNamedGroupShrink(ctx, u.plan, current, receipt, resp.Private); err != nil {
		addAdvisedError(&resp.Diagnostics, "Could not shrink the instance group", "Review the named hosts and pool sizes before applying again.", err)
		return false, false
	}
	return u.patchGroupMetadata(&resp.Diagnostics)
}

func (u groupUpdate) prepareGroupGrowth(current *instancegroup.Group) (groupScaleAttempt, *instancegroup.Group, bool) {
	ctx, resp, g := u.ctx, u.resp, u.group
	var previousReason *string
	if current != nil {
		previousReason = new(reasonString(current.StateReason))
	}
	scale := g.groupGrowthTargets(ctx, u.plan, u.prior, previousReason, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return scale, current, false
	}
	receipt, recorded := groupGrowthKey.get(ctx, resp.Private)
	if current == nil && (recorded || scale.targets.Len() != 0) {
		var err error
		current, err = g.r.readGroupForScale(ctx, g.target, g.held.id)
		if err != nil {
			addWaitError(&resp.Diagnostics, "Could not read the instance group before growing it", err)
			return scale, current, false
		}
	}
	if !recorded {
		return scale, current, false
	}
	want := instanceGroupPoolsFrom(ctx, u.plan.NodePool, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return scale, current, false
	}
	recovering, err := u.recoverGroupGrowth(current, receipt, want, &scale)
	if err != nil {
		addGroupGrowthRefusal(&resp.Diagnostics, err)
		return scale, current, false
	}
	return scale, current, recovering
}

func (u groupUpdate) patchMetadataBeforeGrowth(current *instancegroup.Group, targets instancegroup.PoolTargets, diags *diag.Diagnostics) (bool, bool) {
	if targets.Len() != 0 {
		if err := verifyGroupBeforeGrowth(current, u.group.held, targets); err != nil {
			addGroupGrowthRefusal(diags, err)
			return false, false
		}
	}
	return u.patchGroupMetadata(diags)
}

func verifyGroupBeforeGrowth(current *instancegroup.Group, held deleteIdentity, pools instancegroup.PoolTargets) error {
	if current == nil || current.Id != held.id || uidOf(current.Uid) != held.uid || held.uid == "" {
		return errGroupScaleChanged
	}
	targets := growthTargetSizes(pools)
	for _, pool := range current.PoolSizeMismatches() {
		if _, growing := targets[pool.Pool]; growing {
			return fmt.Errorf("POOL_COUNT_MISMATCH: pool %q asks for %d hosts and holds %d", pool.Pool, pool.Desired, pool.Held)
		}
	}
	return nil
}

func (u groupUpdate) snapshotGroupBeforeGrowth(current *instancegroup.Group, scale *groupScaleAttempt) error {
	g := u.group
	before, known := observeGroupScale(current)
	if scale.receipt.Before.UID != "" {
		before, known = scale.receipt.Before, true
	}
	if known && u.changed {
		group, err := g.r.readGroupForScale(u.ctx, g.target, g.held.id)
		if err != nil {
			return err
		}
		before, known = observeGroupScale(group)
	}
	if known && before.UID == g.held.uid {
		scale.receipt = groupGrowthReceipt{Before: before}
	}
	return nil
}

func (u groupUpdate) patchGroupMetadata(diags *diag.Diagnostics) (synchronous, leftFailed bool) {
	if !u.changed {
		return false, false
	}
	target, prior := u.target, u.prior
	result, sendErr := managedWrite(u.ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
		return u.group.r.meta.instanceGroupScope().Client.UpdateInstanceGroup(ctx, target.region, target.project, prior.ID.ValueString(),
			k0rdent.InstanceGroupUpdateRequest{
				DisplayName: u.metadata.DisplayName,
				Description: u.metadata.Description,
			})
	})
	updated, response, raw, err := sdkResult(result, sendErr)
	if updated == nil {
		addAPIError(diags, "update the instance group", response, raw, err)
		return false, false
	}
	synchronous = statusOf(response) == http.StatusOK
	// The PATCH leaves a failed group failed. One that failed since the plan is still waited on.
	leftFailed = prior.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) &&
		synchronous && updated.State != nil && *updated.State == k0rdent.InstanceGroupStateFailed
	return
}
