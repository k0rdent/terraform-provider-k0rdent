package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func invalidGroupCreate(ctx context.Context, req resource.ModifyPlanRequest, plan tfsdk.Plan) createRefusal {
	if req.State.Raw.IsNull() {
		return invalidGroupCreatePlan(ctx, req.Config, plan)
	}
	// ignore_changes can hide a pool in this request that the create receives.
	var pools types.Map
	if req.Config.GetAttribute(ctx, path.Root(nameNodePool), &pools).HasError() || pools.IsUnknown() || len(pools.Elements()) != 0 {
		return createRefusal{}
	}
	return createRefusal{
		Summary: noGroupCreatePools().Summary(),
		Detail:  "If the new group has no pool, apply stops and keeps the original.",
	}
}

func invalidGroupCreatePlan(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan) createRefusal {
	var pools types.Map
	attribute := path.Root(nameNodePool)
	if plan.GetAttribute(ctx, attribute, &pools).HasError() {
		return createRefusal{}
	}
	// A pool map left out of the create can be unknown because it's computed.
	if pools.IsUnknown() && config.GetAttribute(ctx, attribute, &pools).HasError() {
		return createRefusal{}
	}
	if pools.IsUnknown() || len(pools.Elements()) != 0 {
		return createRefusal{}
	}
	return refusalOf(diag.Diagnostics{noGroupCreatePools()})
}

func noGroupCreatePools() diag.Diagnostic {
	return diag.NewAttributeErrorDiagnostic(path.Root(nameNodePool),
		"An instance group needs at least one node pool",
		"`node_pool` is empty. The platform creates every pool on the ClusterType, but "+
			"refuses a create that names none. Name at least one, with its size. "+
			"Pool ids come from the bound ClusterType version.")
}

func groupPoolCounts(ctx context.Context, planned, prior types.Map) (want, have map[string]int64, diags diag.Diagnostics) {
	want = instanceGroupPoolsFrom(ctx, planned, &diags)
	have = instanceGroupPoolsFrom(ctx, prior, &diags)
	return want, have, diags
}

func retainedPoolChanges(want, have map[string]int64) (grown map[string]int64, shrank bool) {
	grown = make(map[string]int64)
	for id, size := range want {
		current, known := have[id]
		if !known || size == current {
			continue
		}
		if size < current {
			shrank = true
			continue
		}
		grown[id] = size
	}
	return grown, shrank
}

func existingGroupForPoolPlan(ctx context.Context, req resource.ModifyPlanRequest, next tfsdk.Plan, meta *Meta) (instanceGroupModel, clusterTarget, bool) {
	var state, plan instanceGroupModel
	var scratch diag.Diagnostics
	if req.State.Get(ctx, &state).HasError() || next.Get(ctx, &plan).HasError() || replacedOtherwise(ctx, req, plan, state) {
		return state, clusterTarget{}, false
	}
	target, ok := resolveScope(meta, state.Region, state.Project, &scratch)
	return state, target, ok
}

func addedPoolIDs[W, H any](want map[string]W, have map[string]H) []string {
	var added []string
	for _, id := range sortedKeys(want) {
		if _, known := have[id]; !known {
			added = append(added, id)
		}
	}
	return added
}

func addNoPoolError(diags *diag.Diagnostics, group, pool string, held map[string]int64) {
	diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(pool),
		fmt.Sprintf("Instance group %q has no pool %q", group, pool),
		fmt.Sprintf("The platform reports the pools %s on this group, so it has nothing to scale "+
			"under this id. Pool ids come from the bound ClusterType version. Fix the id in "+
			"`node_pool`, or remove it.", quoteEach(sortedKeys(held))))
}

func quoteEach(ids []string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = fmt.Sprintf("%q", id)
	}
	return strings.Join(q, ", ")
}

// ModifyPlan can't see attribute-level replacements in resp.RequiresReplace, so
// this compares again, by the schema's own rules. A stricter comparison would
// turn a named release into a replacement of the group.
func replacedOtherwise(ctx context.Context, req resource.ModifyPlanRequest, plan, state instanceGroupModel) bool {
	if !sameGroupIdentity(plan, state) || refNamesAnotherBinding(plan.ClusterType, state.ClusterType, state.ClusterTypeResolved) {
		return true
	}
	if plan.SSHAccess.Equal(state.SSHAccess) {
		return false
	}
	var scratch diag.Diagnostics
	writeOnly, unknown, d := configuredWriteOnlyKeys(ctx, req.Config)
	return unknown || d.HasError() || !keysMoved(ctx, state.SSHAccess, plan.SSHAccess, writeOnly, loadFingerprints(ctx, req.Private), &scratch)
}

func sameGroupIdentity(plan, state instanceGroupModel) bool {
	return plan.ID.Equal(state.ID) && plan.Region.Equal(state.Region) && plan.Project.Equal(state.Project)
}

func (r *instanceGroupResource) platformPools(ctx context.Context, target clusterTarget, id string) (map[string]int64, error) {
	got, err := r.meta.instanceGroupScope().Client.GetInstanceGroup(ctx, target.region, target.project, id, nil)
	if err != nil {
		return nil, err
	}
	sizes := instanceGroupPoolSizes(got.Value, nil)
	if sizes == nil {
		return nil, errors.New("getInstanceGroup answered 200 OK with no node pools")
	}
	return sizes, nil
}
