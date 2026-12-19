package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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

type groupScaleAttempt struct {
	targets        instancegroup.PoolTargets
	previousReason *string
	receipt        groupGrowthReceipt
	recordRequest  func(context.Context) error
	refused        bool
	accepted       *instancegroup.Group
	strict         bool
}

func (g heldGroup) settleAfterChange(ctx context.Context, scale groupScaleAttempt) (*instancegroup.Group, diag.Diagnostics) {
	var diags diag.Diagnostics
	last, err := g.waitForGroupScale(ctx, scale.execution())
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
	if moved := held.check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		diags.AddError("The instance group changed identity after the scale",
			redactDiagnosticText(moved.Error()+". Run a fresh plan to reconcile state."))
		return false
	}
	if group.State == nil || *group.State != k0rdent.InstanceGroupStateActive {
		return false
	}
	reason := reasonString(group.StateReason)
	if reason == "" {
		return false
	}
	// An active group can still carry the previous scale's reason. A changed
	// reason or a shortfall on a pool in this request is evidence of failure.
	newReason := scale.previousReason != nil && *scale.previousReason != reason
	if !newReason && !groupScaleHasShortfall(group, scale.targets) {
		return false
	}
	diags.AddError("The instance group scale failed", redactDiagnosticText(fmt.Sprintf(
		"The platform reports instance group `%s` as `%s` after its scale failed with `%s`: %s\n\n"+
			"Retry with the same growth target so the provider can verify and resume a partial scale. "+
			"If the operation cannot be verified, send a correction outside Terraform that sets each affected pool's "+
			"desired count to the number of hosts it holds, then run `terraform apply -refresh-only`.",
		held.id, *group.State, reason, deref(group.StateMessage))))
	return true
}

func groupScaleHasShortfall(group *instancegroup.Group, targets instancegroup.PoolTargets) bool {
	sizes := growthTargetSizes(targets)
	for _, pool := range group.PoolSizeMismatches() {
		if target, ok := sizes[pool.Pool]; ok && pool.Desired == target && pool.Held < pool.Desired {
			return true
		}
	}
	return false
}

func (g heldGroup) groupGrowthTargets(ctx context.Context, plan, state instanceGroupModel, previousReason *string, diags *diag.Diagnostics) groupScaleAttempt {
	want, have, decode := groupPoolCounts(ctx, plan.NodePool, state.NodePool)
	diags.Append(decode...)
	if diags.HasError() {
		return groupScaleAttempt{}
	}

	added := addedPoolIDs(want, have)
	if len(added) > 0 {
		held, err := g.r.platformPools(ctx, g.target, g.held.id)
		if err != nil {
			addAdvisedError(diags, "Could not read the instance group's pools",
				fmt.Sprintf("`node_pool` names pools that state doesn't hold, and reading %q to size them "+
					"failed, so nothing was scaled. Run `terraform apply` again.", g.held.id), err)
			return groupScaleAttempt{}
		}
		for _, poolID := range added {
			current, ok := held[poolID]
			if !ok {
				addNoPoolError(diags, g.held.id, poolID, held)
				return groupScaleAttempt{}
			}
			if want[poolID] < current {
				diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(poolID),
					fmt.Sprintf("Pool %q holds more hosts than configured", poolID),
					fmt.Sprintf("The platform says pool %q asks for %d hosts, and `node_pool` names %d. "+
						"The plan could not verify an in-place release or plan a "+
						"replacement, so nothing was changed. Run `terraform plan` again, which plans the "+
						"replacement, or set the size to %d.", poolID, current, want[poolID], current))
				return groupScaleAttempt{}
			}
			have[poolID] = current
		}
	}

	grown, _ := retainedPoolChanges(want, have)
	targets := groupPoolTargets(grown, diags)
	if diags.HasError() || targets.Len() == 0 {
		return groupScaleAttempt{}
	}
	return groupScaleAttempt{targets: targets, previousReason: previousReason}
}

func groupPoolTargets(counts map[string]int64, diags *diag.Diagnostics) instancegroup.PoolTargets {
	targets, invalid := instancegroup.NewPoolTargets(counts)
	if invalid != nil {
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(invalid.Pool).AtName("size"),
			"Instance group pool size is out of range", invalid.Error())
	}
	return targets
}

// readGroupForScale returns a nil group and nil error only for a missing group.
func (r *instanceGroupResource) readGroupForScale(ctx context.Context, target clusterTarget, id string) (*instancegroup.Group, error) {
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return nil, provisionalFailure{err: err}
	case err != nil:
		return nil, err
	case group != nil:
		return group, nil
	case isNotFound(resp, raw):
		return nil, nil
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return nil, provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return nil, refused
		}
		return nil, answeredWithout(resp, instanceGroupKind)
	}
}

func (s groupScaleAttempt) execution() string {
	if s.accepted == nil {
		return ""
	}
	return deref(s.accepted.ExecutionId)
}

func (g heldGroup) waitForGroupScale(ctx context.Context, execution string) (*instancegroup.Group, error) {
	if execution == "" {
		return g.r.waitForSettled(ctx, g.target, g.held.id)
	}
	return g.r.waitForSettled(ctx, g.target, g.held.id, func(group *instancegroup.Group) error {
		return verifyGroupScaleObservation(g.held, execution, group)
	})
}
