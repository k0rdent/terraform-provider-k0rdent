package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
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
	resp.Diagnostics.Append(unread...)
	if refusal == "" && len(rt.steps) > 0 {
		h := heldCluster{client: r.meta.Client, target: target, id: prior.ID.ValueString()}
		refusal, ok = h.planPools(ctx, req, rt, &unread)
		if !ok {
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
		resp.Diagnostics.AddAttributeWarning(attr, versionRefusal, redactDiagnosticText(refusal+refusedAtApply(bound, false)))
		return
	}
	if len(rt.steps) == 0 {
		return
	}
	if rt.kubernetes != "" {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameKubernetesVersion), types.StringValue(rt.kubernetes))...)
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

func (h heldCluster) planPools(ctx context.Context, req resource.ModifyPlanRequest, rt upgradeRoute, diags *diag.Diagnostics) (string, bool) {
	var planned types.Map
	diags.Append(req.Plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	if diags.HasError() || planned.IsUnknown() || anyPoolCountUnknown(planned) {
		return "", !diags.HasError()
	}
	want, d := clusterPoolsFromModel(ctx, planned)
	diags.Append(d...)
	h.uid = heldUID(ctx, req.Private)
	have, ok := nodeCountsOf(ctx, readPlannedCluster(ctx, h), diags)
	if !ok {
		return "", false
	}
	_, refusal := schedulePools(have, want, rt.bounds)
	return refusal, true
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
