package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// A failed grow leaves desiredCount at the target. Record only live
// counts the platform reported for managed pools.
func recordFailedGroupScale(ctx context.Context, group instancegroup.Group, plan instanceGroupModel, resp *resource.UpdateResponse) {
	managed := plan.NodePool.Elements()
	for _, pool := range group.NodePools {
		if _, ok := managed[pool.NodePool]; !ok {
			continue
		}
		if held, known := pool.HeldCount(); known {
			at := path.Root(nameNodePool).AtMapKey(pool.NodePool)
			value := instanceGroupPoolModel{Size: types.Int64Value(min(held, pool.DesiredCount))}
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, at, value)...)
		}
	}
}

func (g heldGroup) settleAfterChange(ctx context.Context, scale groupScaleAttempt) (*instancegroup.Group, diag.Diagnostics) {
	var diags diag.Diagnostics
	last, err := g.settledGroup(ctx, growthTargetSizes(scale.targets))
	if err != nil {
		addWaitError(&diags, groupSettlementFailed, err)
		return nil, diags
	}
	if scale.targets.Len() != 0 && addGroupScaleOutcomeError(last, g.held, scale, &diags) {
		return last, diags
	}
	return nil, diags
}

func addGroupScaleOutcomeError(group *instancegroup.Group, held deleteIdentity, scale groupScaleAttempt, diags *diag.Diagnostics) bool {
	// An active group can still carry the previous scale's reason. A changed
	// reason or a shortfall on a pool in this request is evidence of failure.
	reason := reasonString(group.StateReason)
	newReason := reason != "" && scale.previousReason != nil && *scale.previousReason != reason
	if !newReason && !groupScaleHasShortfall(group, scale.targets) {
		return false
	}
	diags.AddError("The instance group scale failed", redactDiagnosticText(fmt.Sprintf(
		"The platform reports instance group `%s` as `%s` after its scale failed with `%s`: %s\n\n"+
			"State records the hosts each pool holds. Apply again to grow from there. "+
			"To keep those hosts instead, set each pool's size to the number it holds.",
		held.id, stateString(group.State), cmp.Or(reason, "no reason given"), deref(group.StateMessage))))
	return true
}

func growthTargetSizes(targets instancegroup.PoolTargets) map[string]int64 {
	sizes := make(map[string]int64, targets.Len())
	for _, target := range derefOrNil(targets.ScaleUpRequest().NodePools) {
		sizes[target.NodePool] = int64(target.Size)
	}
	return sizes
}

func groupScaleHasShortfall(group *instancegroup.Group, targets instancegroup.PoolTargets) bool {
	for id, size := range growthTargetSizes(targets) {
		pool, _ := groupPool(group, id)
		if held, known := pool.HeldCount(); known && held < size {
			return true
		}
	}
	return false
}

func groupPoolTargets(counts map[string]int64, diags *diag.Diagnostics) instancegroup.PoolTargets {
	targets, invalid := instancegroup.NewPoolTargets(counts)
	if invalid != nil {
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(invalid.Pool).AtName("size"),
			"Instance group pool size is out of range", invalid.Error())
	}
	return targets
}
