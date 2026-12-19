package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (r *instanceGroupResource) planGroupGrowthRecovery(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	receipt, recorded := groupGrowthKey.get(ctx, req.Private)
	if !recorded {
		return
	}
	state, target, ok := existingGroupForPoolPlan(ctx, req.State, resp.Plan, r.meta)
	if !ok || state.UID.ValueString() != receipt.Before.UID {
		return
	}
	var counts types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameNodePool), &counts)...)
	want := instanceGroupPoolsFrom(ctx, counts, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	held := deleteIdentity{id: state.ID.ValueString(), uid: state.UID.ValueString()}
	current, err := r.readGroupForScale(ctx, target, held.id)
	if err != nil {
		return
	}
	checked, err := receipt.inspect(held, current)
	if err != nil {
		return
	}
	switch {
	case checked.waitingForGrowth(current):
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
		resp.Diagnostics.AddWarning("Instance group growth is still settling", "The update will wait for the recorded operation and verify the resulting pool sizes.")
	case checked.acceptsHeld(want):
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
		resp.Diagnostics.AddWarning("Instance group will accept the held counts",
			"The update will verify the recorded growth, reconcile the desired counts to the held counts, and retire the growth receipt.")
	}
}

func (r *instanceGroupResource) refreshGroupGrowth(ctx context.Context, held deleteIdentity, group *instancegroup.Group, resp *resource.ReadResponse) {
	if receipt, ok := groupGrowthKey.get(ctx, resp.Private); ok {
		if checked, err := receipt.inspect(held, group); err == nil {
			resp.Diagnostics.Append(saveGroupGrowth(ctx, resp.Private, checked)...)
		}
	}
}

// recoverGroupGrowth verifies pending reads and performs at most one correction.
// A subsequent growth is prepared here and recorded before it is sent.
func (u groupUpdate) recoverGroupGrowth(current *instancegroup.Group, receipt groupGrowthReceipt, want map[string]int64, scale *groupScaleAttempt) (bool, error) {
	ctx, g, private := u.ctx, u.group, u.resp.Private
	current, checked, err := g.observeRecordedGrowth(ctx, current, receipt, private)
	if err != nil {
		return false, err
	}
	if checked.Stage == "" {
		prepareGrowthAfterCompletion(current, scale)
		return false, nil
	}

	growing := growthTargetSizes(scale.targets)
	siblings := checked.siblingGrowth(want, growing)
	accept := checked.acceptsHeld(want)
	if !accept && len(siblings) == 0 {
		if targetErr := checkRecordedGrowthTargets(checked, want, growing); targetErr != nil {
			return false, targetErr
		}
	}
	if checked.Stage == scaleSettledShort || checked.Stage == scaleCorrectionRequested {
		checked, err = g.correctGroupSize(ctx, checked, private)
		if err != nil {
			return false, err
		}
	}
	if accept {
		scale.targets = instancegroup.PoolTargets{}
		return true, storeGroupGrowth(ctx, private, groupGrowthReceipt{})
	}
	if err := prepareFollowOnGrowth(checked, siblings, scale); err != nil {
		return false, err
	}
	return true, nil
}

func (g heldGroup) observeRecordedGrowth(ctx context.Context, current *instancegroup.Group, receipt groupGrowthReceipt, private privateWriter) (*instancegroup.Group, groupGrowthReceipt, error) {
	checked, err := receipt.inspect(g.held, current)
	if err != nil {
		return current, checked, err
	}
	if err := storeGroupGrowth(ctx, private, checked); err != nil {
		return current, checked, err
	}
	if checked.waitingForGrowth(current) {
		return g.waitForRecordedGrowth(ctx, checked, private)
	}
	return current, checked, nil
}

func prepareGrowthAfterCompletion(current *instancegroup.Group, scale *groupScaleAttempt) {
	live, _ := snapshotGroupScale(current)
	counts := growthTargetSizes(scale.targets)
	for id, size := range counts {
		if live.Pools[id].Held >= size {
			delete(counts, id)
		}
	}
	scale.receipt.Before = live
	var diags diag.Diagnostics
	scale.targets = groupPoolTargets(counts, &diags)
}

func checkRecordedGrowthTargets(checked groupGrowthReceipt, want, growing map[string]int64) error {
	for id, size := range checked.Targets {
		if planned, ok := want[id]; !ok || planned != size {
			return fmt.Errorf("the configured target for pool %q differs from the recorded target %d", id, size)
		}
	}
	for id := range growing {
		if _, ok := checked.Targets[id]; !ok && want[id] != checked.Before.Pools[id].Held {
			return fmt.Errorf("pool %q was not in the recorded growth request", id)
		}
	}
	return nil
}

func prepareFollowOnGrowth(checked groupGrowthReceipt, siblings map[string]int64, scale *groupScaleAttempt) error {
	grown := siblings
	if len(grown) == 0 {
		// A saved plan can still ask to grow pools that reached their targets
		// before the correction. Only send the remaining increases.
		grown = map[string]int64{}
		for id, size := range checked.Targets {
			if checked.Before.Pools[id].Held < size {
				grown[id] = size
			}
		}
	}
	var diags diag.Diagnostics
	scale.targets = groupPoolTargets(grown, &diags)
	if diags.HasError() {
		return errors.New(diags.Errors()[0].Detail())
	}
	scale.strict = true
	scale.previousReason = &checked.Before.Reason
	scale.receipt = checked
	return nil
}

func (g heldGroup) waitForRecordedGrowth(ctx context.Context, receipt groupGrowthReceipt, private privateWriter) (*instancegroup.Group, groupGrowthReceipt, error) {
	checked := receipt
	group, err := g.r.waitForSettled(ctx, g.target, g.held.id, func(current *instancegroup.Group) error {
		next, err := checked.inspect(g.held, current)
		if err != nil {
			return err
		}
		checked = next
		return storeGroupGrowth(ctx, private, checked)
	})
	return group, checked, err
}

func (g heldGroup) correctGroupSize(ctx context.Context, receipt groupGrowthReceipt, private privateWriter) (groupGrowthReceipt, error) {
	_, sizes := receipt.correction()
	pools, invalid := instancegroup.NewPoolTargets(sizes)
	if invalid != nil {
		return receipt, invalid
	}
	receipt.Stage = scaleCorrectionRequested
	if err := storeGroupGrowth(ctx, private, receipt); err != nil {
		return receipt, err
	}
	answer, err := g.sendVerifiedGroupScale(ctx, receipt.Before, pools.ScaleUpRequest())
	if err != nil {
		return receipt, err
	}
	corrected, err := receipt.inspect(g.held, answer)
	if err != nil || corrected.Stage != scaleCorrected {
		return receipt, errGroupScaleChanged
	}
	return corrected, storeGroupGrowth(ctx, private, corrected)
}
