package provider

import (
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// applyGroupGrowth records admission intent before the write. The previous
// corrected snapshot remains usable if the API explicitly refuses a follow-on.
func (g heldGroup) applyGroupGrowth(ctx context.Context, plan instanceGroupModel, scale groupScaleAttempt, resp *resource.UpdateResponse) {
	prior := scale.receipt
	receipt := groupGrowthReceipt{Stage: scaleRequested, Before: prior.Before, Targets: growthTargetSizes(scale.targets)}
	if scale.strict && prior.Stage != scaleRequested {
		receipt.Stage = scaleFollowOnRequested
	}
	tracked := receipt.canTrackRequest()
	if tracked {
		scale.recordRequest = func(ctx context.Context) error {
			return storeGroupGrowth(ctx, resp.Private, receipt)
		}
		ctx = withPermit(ctx, g.groupScalePermit(receipt.Before))
	} else if scale.strict {
		addGroupGrowthRefusal(&resp.Diagnostics, errGroupScaleChanged)
		return
	}

	resp.Diagnostics.Append(g.scaleOnce(ctx, scale.targets.ScaleUpRequest(), &scale)...)
	if resp.Diagnostics.HasError() {
		if tracked && scale.refused {
			resp.Diagnostics.Append(saveGroupGrowth(ctx, resp.Private, prior)...)
		}
		return
	}
	if !tracked {
		failed, settled := g.settleAfterChange(ctx, scale)
		resp.Diagnostics.Append(settled...)
		if failed != nil {
			recordFailedGroupScale(ctx, *failed, plan, resp)
		}
		return
	}

	g.settleTrackedGroupGrowth(ctx, plan, scale, receipt, resp)
}

func (g heldGroup) settleTrackedGroupGrowth(ctx context.Context, plan instanceGroupModel, scale groupScaleAttempt, receipt groupGrowthReceipt, resp *resource.UpdateResponse) {
	if scale.receipt.ResendRefused {
		receipt = scale.receipt
	} else {
		receipt.Admission = groupScaleAccepted(g.held, scale.accepted, receipt.Targets)
	}
	resp.Diagnostics.Append(saveGroupGrowth(ctx, resp.Private, receipt)...)
	if resp.Diagnostics.HasError() {
		return
	}
	group, receipt, err := g.waitForRecordedGrowth(ctx, receipt, resp.Private)
	if errors.Is(err, errGroupGrowthResendRefused) {
		addGroupGrowthRefusal(&resp.Diagnostics, err)
		return
	}
	if err != nil {
		addWaitError(&resp.Diagnostics, groupSettlementFailed, err)
		return
	}
	if receipt.Stage == scaleRequested || receipt.Stage == scaleFollowOnRequested {
		addGroupGrowthRefusal(&resp.Diagnostics, errGroupScaleChanged)
		return
	}
	if scale.receipt.ResendRefused && receipt.Stage == "" {
		return
	}
	if addGroupScaleOutcomeError(group, g.held, scale, &resp.Diagnostics) {
		recordFailedGroupScale(ctx, *group, plan, resp)
	}
}
