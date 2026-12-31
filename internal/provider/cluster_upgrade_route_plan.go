package provider

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) planUpgradeRoute(ctx context.Context, prior clusterModel, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, bound, want string) {
	attr := path.Root(nameClusterType)
	if r.meta == nil {
		return
	}
	target, ok := resolveScope(r.meta, prior.Region, prior.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	// The update reads the route again and stops before it sends anything.
	var unread diag.Diagnostics
	rt, refusal, ok := r.route(ctx, target.region, bound, want, &unread)
	if !ok {
		refuseAtApply(ctx, nameCluster, req, resp, unread)
		return
	}
	// The catalog fixes the target version even when pool checks are pending.
	if rt.kubernetes != "" {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameKubernetesVersion), types.StringValue(rt.kubernetes))...)
	}
	resp.Diagnostics.Append(unread...)
	if refusal == "" && len(rt.steps) > 0 {
		h := heldCluster{client: r.meta.Client, target: target, id: prior.ID.ValueString()}
		refusal = h.planPools(ctx, req, rt, &unread)
		if unread.HasError() {
			refuseAtApply(ctx, nameCluster, req, resp, unread)
			return
		}
	}
	if len(rt.steps) > 0 {
		counts := changedClusterPoolCounts(ctx, req, resp)
		last := rt.bounds[len(rt.bounds)-1]
		typeID, versionID := refTypeAndVersion(want)
		var found diag.Diagnostics
		poolBounds{last, typeID, versionID}.check(counts, nameNodeCount, "", &found)
		refuseAtApply(ctx, nameCluster, req, resp, found)
		if found.HasError() {
			return
		}
	}
	if refusal != "" {
		detail := cmp.Or(missingUpgradePoolWarning(refusal), refusal+refusedAtApply(bound, false))
		resp.Diagnostics.AddAttributeWarning(attr, versionRefusal, redactDiagnosticText(detail))
		return
	}
	if len(rt.steps) == 0 {
		return
	}
	numbers := make([]string, len(rt.steps))
	for i, s := range rt.steps {
		numbers[i] = fmt.Sprint(*s.Version)
	}
	unit := "steps"
	if len(rt.steps) == 1 {
		unit = "step"
	}
	resp.Diagnostics.AddAttributeWarning(attr,
		fmt.Sprintf("This plan upgrades the cluster in %d %s", len(rt.steps), unit),
		fmt.Sprintf("Through version %s, one upgrade per version, each waited out before the next. "+
			"If a step fails, the apply stops there and state records the version the cluster reached.",
			strings.Join(numbers, ", then ")))
}

func (h heldCluster) planPools(ctx context.Context, req resource.ModifyPlanRequest, rt upgradeRoute, diags *diag.Diagnostics) string {
	var planned types.Map
	diags.Append(req.Plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	if diags.HasError() || planned.IsUnknown() {
		return ""
	}
	// The plan can name a pool before it knows the pool's count.
	pools := planned.Elements()
	want := make(map[string]int, len(pools))
	for id := range pools {
		want[id] = 0
	}
	h.uid = heldUID(ctx, req.Private)
	answer := h.readUpgradePools(ctx, readPlannedCluster(ctx, h), want)
	have, ok := nodeCountsOf(ctx, answer, diags)
	if !ok {
		return ""
	}
	if refusal := rt.refuseMissingPool(have, want); refusal != "" {
		// Check the pool after the running operation settles.
		if cancellable(cluster.LifecycleState(*answer.cluster)) {
			return ""
		}
		return refusal
	}
	if anyPoolCountUnknown(planned) {
		return ""
	}
	counts, d := clusterPoolsFromModel(ctx, planned)
	diags.Append(d...)
	_, refusal := rt.scheduleExistingPools(have, counts)
	return refusal
}

func anyPoolCountUnknown(pools types.Map) bool {
	for _, pool := range pools.Elements() {
		obj, ok := pool.(types.Object)
		if !ok || obj.IsUnknown() {
			return true
		}
		if count, ok := obj.Attributes()[nameNodeCount].(types.Int64); ok && count.IsUnknown() {
			return true
		}
	}
	return false
}
