package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

const (
	versionRefusal   = "Cannot move the cluster to a different version of its ClusterType"
	opReadCluster    = "read the cluster"
	opUpgradeCluster = "upgrade the cluster"
)

func refusedAtApply(bound string, waits bool) string {
	return fmt.Sprintf(" The apply checks this again. If it still holds, the apply fails before it changes "+
		"anything on this cluster. `terraform destroy` isn't affected. "+
		"To leave the version as it is, set `cluster_type` to %q, the version in state.", bound) + keepFailed(waits)
}

func sentNothing(bound string, waits bool) string {
	return fmt.Sprintf(" This apply sent nothing that changes the cluster. To apply the rest of the "+
		"configuration, set `cluster_type` back to %q, the version in state.", bound) + keepFailed(waits)
}

func keepFailed(waits bool) string {
	if !waits {
		return ""
	}
	return " Set `on_failed = \"keep\"` too, or the next apply waits for the `failed` cluster and fails if it " +
		"stays `failed`."
}

type upgradeVersions struct{ cluster.VersionIndex }

func indexUpgradeVersions(versions []k0rdent.ClusterTypeVersion) upgradeVersions {
	return upgradeVersions{cluster.VersionHistory(versions).ByID()}
}

func (byID upgradeVersions) path(boundID, targetID string) ([]k0rdent.ClusterTypeVersion, string) {
	bound, ok := byID.Get(boundID)
	if !ok {
		return nil, fmt.Sprintf("State has the cluster bound to version id %q, which its "+
			"ClusterType does not list, so there is no telling whether %q is later.", boundID, targetID)
	}
	target, ok := byID.Get(targetID)
	if !ok {
		return nil, fmt.Sprintf("`cluster_type` names version id %q, which is not a version of this "+
			"cluster's ClusterType. A cluster moves only between versions of the ClusterType it was "+
			"created from; naming another ClusterType replaces the cluster.", targetID)
	}
	from, to := *bound.Version, *target.Version
	switch {
	case to == from:
		return nil, ""
	case to < from:
		return nil, fmt.Sprintf("`cluster_type` names version %d, and state has the cluster on version %d. "+
			"Upgrades are forward-only, so the cluster cannot be moved back, and replacing it would "+
			"destroy it to change a version. If the cluster was upgraded outside Terraform, set "+
			"`cluster_type` to the version a refresh records. To rebuild it at an earlier version on purpose, "+
			"destroy it first, then apply.", to, from)
	case target.Status != k0rdent.ClusterTypeVersionStatusAvailable:
		return nil, fmt.Sprintf("Version %d is `%s`. Only an `available` version can be upgraded to.",
			to, target.Status)
	}

	return byID.AvailableSteps(from, to), ""
}

type versionBounds struct {
	number int32
	pools  map[string]k0rdent.ClusterTypeNodePool
}

func upgradeBounds(number int32, nodes []template.ClusterTypeNodePool) versionBounds {
	pools := make(map[string]k0rdent.ClusterTypeNodePool, len(nodes))
	for _, node := range nodes {
		pools[node.Id] = k0rdent.ClusterTypeNodePool{NodeCountMin: node.NodeCountMin, NodeCountMax: node.NodeCountMax}
	}
	return versionBounds{number: number, pools: pools}
}

func (v versionBounds) fits(pool string, count int) bool {
	p, ok := v.pools[pool]
	if !ok {
		return true
	}
	return (p.NodeCountMin == nil || count >= int(*p.NodeCountMin)) &&
		(p.NodeCountMax == nil || count <= int(*p.NodeCountMax))
}

func (v versionBounds) allows(pool string) string {
	p := v.pools[pool]
	lo := int32(0)
	if p.NodeCountMin != nil {
		lo = *p.NodeCountMin
	}
	if p.NodeCountMax == nil {
		return fmt.Sprintf("version %d allows at least %d", v.number, lo)
	}
	return fmt.Sprintf("version %d allows %d to %d", v.number, lo, *p.NodeCountMax)
}

type upgradeRoute struct {
	steps      []k0rdent.ClusterTypeVersion
	bounds     []versionBounds
	kubernetes string
}

func (r *clusterResource) route(ctx context.Context, region, bound, want string, diags *diag.Diagnostics) (upgradeRoute, string, bool) {
	typeID, boundID := refTypeAndVersion(bound)
	_, wantID := refTypeAndVersion(want)
	versions, ok := listVersions(ctx, r.meta, region, typeID, nil, diags)
	if !ok {
		return upgradeRoute{}, "", false
	}
	index := indexUpgradeVersions(versions)
	steps, refusal := index.path(boundID, wantID)
	if len(steps) == 0 {
		return upgradeRoute{}, refusal, true
	}
	from, _ := index.Get(boundID)
	held, found := readHistoryVersion(ctx, r.meta, region, typeID, from, diags)
	if !found {
		return upgradeRoute{}, "", false
	}
	out := upgradeRoute{steps: steps, bounds: []versionBounds{upgradeBounds(*from.Version, held.NodePools)}}
	for _, step := range steps {
		v, found := readHistoryVersion(ctx, r.meta, region, typeID, step, diags)
		if !found {
			return upgradeRoute{}, "", false
		}
		number := *step.Version
		if v.K8s == nil {
			return upgradeRoute{}, fmt.Sprintf("Version %d is the next available version on the way and has "+
				"no Kubernetes configuration, so the platform cannot upgrade a Kubernetes cluster into it. "+
				"It does not skip such a version either, so no later version is reachable by upgrade until "+
				"version %d is deprecated on the platform.", number, number), true
		}
		out.kubernetes = v.K8s.K0sVersion
		out.bounds = append(out.bounds, upgradeBounds(number, v.NodePools))
	}
	return out, "", true
}

// at[pool] = k sends that pool's scale while the cluster is on route[k], before step k+1.
func schedulePools(have, want map[string]int, route []versionBounds) (map[string]int, string) {
	at := map[string]int{}
	for _, pool := range sortedKeys(have) {
		c := have[pool]
		n, managed := want[pool]
		if !managed {
			n = c
		}
		k, ok := earliestStep(pool, c, n, route)
		if !ok {
			var all []string
			for _, v := range route {
				all = append(all, v.allows(pool))
			}
			if c == n {
				return nil, fmt.Sprintf("Node pool %q has %d nodes, which the route does not allow throughout: "+
					"%s. The platform refuses an upgrade into a version whose bounds the current count "+
					"breaks. Set `node_pool[%q].node_count` to a count every version on the way allows.",
					pool, c, strings.Join(all, ", "), pool)
			}
			return nil, fmt.Sprintf("Node pool %q cannot go from %d to %d across this upgrade: %s. A scale "+
				"is checked against the version the cluster is on and an upgrade against the version it "+
				"moves to, and no order of the two keeps the pool within bounds throughout. Choose a count "+
				"every version on the way allows, or upgrade in smaller steps.",
				pool, c, n, strings.Join(all, ", "))
		}
		if c != n {
			at[pool] = k
		}
	}
	return at, ""
}

func earliestStep(pool string, current, desired int, route []versionBounds) (int, bool) {
	if len(route) == 0 {
		return 0, false
	}
	if current == desired {
		return 0, poolFitsRoute(pool, current, route[1:])
	}
	step := len(route)
	for step > 0 && route[step-1].fits(pool, desired) {
		step--
	}
	if step == len(route) || !poolFitsRoute(pool, current, route[1:step+1]) {
		return 0, false
	}
	return step, true
}

func poolFitsRoute(pool string, count int, route []versionBounds) bool {
	return !slices.ContainsFunc(route, func(bounds versionBounds) bool {
		return !bounds.fits(pool, count)
	})
}

func (r *clusterResource) planVersionChange(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var configured types.String
	var prior clusterModel
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameClusterType), &configured)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() || configured.IsNull() {
		return
	}
	if configured.IsUnknown() {
		markClusterVersionUnknown(ctx, resp)
		return
	}
	want, bound := configured.ValueString(), boundRef(prior)
	change, refusal := classifyRefChange(want, bound, k0rdent.ClusterState(prior.State.ValueString()))
	if change != refUpgrade && change != refRefused {
		return
	}
	markClusterVersionUnknown(ctx, resp)

	attr := path.Root(nameClusterType)
	if change == refRefused {
		var onFailed types.String
		resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onFailedAttribute), &onFailed)...)
		waits := waitsOnFailed(onFailed, lastFailed(ctx, req.Private))
		resp.Diagnostics.AddAttributeWarning(attr, versionRefusal, redactDiagnosticText(refusal+refusedAtApply(bound, waits)))
		return
	}
	r.planUpgradeRoute(ctx, prior, req, resp, bound, want)
}

func markClusterVersionUnknown(ctx context.Context, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("cluster_type_resolved"), types.StringUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameKubernetesVersion), types.StringUnknown())...)
}

func (r *clusterResource) planUpgradeRoute(ctx context.Context, prior clusterModel, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, bound, want string) {
	attr := path.Root(nameClusterType)
	if r.meta == nil {
		return
	}
	target, ok := resolveScope(r.meta, prior.Region, prior.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	rt, refusal, ok := r.route(ctx, target.region, bound, want, &resp.Diagnostics)
	if !ok {
		return
	}
	if refusal == "" && len(rt.steps) > 0 {
		refusal, ok = r.planPools(ctx, target, prior, req, rt, &resp.Diagnostics)
		if !ok {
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

func (r *clusterResource) planPools(ctx context.Context, target clusterTarget, prior clusterModel, req resource.ModifyPlanRequest, rt upgradeRoute, diags *diag.Diagnostics) (string, bool) {
	var planned types.Map
	diags.Append(req.Plan.GetAttribute(ctx, path.Root(nameNodePool), &planned)...)
	if diags.HasError() || planned.IsUnknown() || anyPoolCountUnknown(planned) {
		return "", !diags.HasError()
	}
	want, d := clusterPoolsFromModel(ctx, planned)
	diags.Append(d...)
	h := heldCluster{r.meta.Client, target, prior.ID.ValueString(), heldUID(ctx, req.Private)}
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

func (r *clusterResource) settledCounts(ctx context.Context, h heldCluster, diags *diag.Diagnostics) (map[string]int, bool) {
	return nodeCountsOf(ctx, h.get(ctx), diags)
}

func nodeCountsOf(ctx context.Context, a clusterAnswer, diags *diag.Diagnostics) (map[string]int, bool) {
	switch a.kind {
	case clusterGone, clusterUnreadable:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
		return nil, false
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, "node count read").Error())
		return nil, false
	}
	observed := a.cluster.SettledSizes().ByID
	counts := make(map[string]int, len(observed))
	for id, total := range observed {
		count, ok := clusterPoolSizeForWrite(id, total, diags)
		if !ok {
			return nil, false
		}
		counts[id] = count
	}
	return counts, true
}

func bindingMoves(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, diags *diag.Diagnostics) bool {
	var configured types.String
	var prior clusterModel
	diags.Append(plan.GetAttribute(ctx, path.Root(nameClusterType), &configured)...)
	diags.Append(state.Get(ctx, &prior)...)
	if diags.HasError() || configured.IsUnknown() {
		return true
	}
	change, _ := classifyRefChange(configured.ValueString(), boundRef(prior), "")
	return change != refUnchanged
}

func boundRef(m clusterModel) string {
	if v := m.ClusterTypeResolved.ValueString(); v != "" {
		return v
	}
	return m.ClusterType.ValueString()
}

func (r *clusterResource) recordPass(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State, diags *diag.Diagnostics) (string, map[string]int, bool) {
	reached, found, d := r.projectAnswer(ctx, h.target, h.get(ctx), recordedOver(ctx, plan, st), "upgrade readback", opReadCluster, false)
	diags.Append(d...)
	if diags.HasError() {
		return "", nil, false
	}
	if !found {
		diags.AddError("The cluster disappeared during the upgrade",
			fmt.Sprintf("Reading %q answered 404.", h.id))
		return "", nil, false
	}
	diags.Append(st.Set(ctx, &reached)...)
	have, d := clusterPoolsFromModel(ctx, reached.NodePool)
	diags.Append(d...)
	if diags.HasError() {
		return "", nil, false
	}
	return reached.ClusterTypeResolved.ValueString(), have, true
}

func (r *clusterResource) checkRoute(ctx context.Context, target clusterTarget, want, bound string, have, wantPools map[string]int, diags *diag.Diagnostics) (upgradeRoute, map[string]int, string, bool) {
	rt, refusal, ok := r.route(ctx, target.region, bound, want, diags)
	if !ok {
		return upgradeRoute{}, nil, "", false
	}
	var at map[string]int
	switch {
	case refusal != "":
	case len(rt.steps) == 0:
		refusal = fmt.Sprintf("`cluster_type` names %s, the version in state, under a "+
			"different origin than state's %s.", want, bound)
	default:
		at, refusal = schedulePools(have, wantPools, rt.bounds)
	}
	return rt, at, refusal, true
}

func (r *clusterResource) replan(ctx context.Context, target clusterTarget, want, bound string, have, wantPools map[string]int, diags *diag.Diagnostics) (upgradeRoute, map[string]int, bool) {
	rt, at, refusal, ok := r.checkRoute(ctx, target, want, bound, have, wantPools, diags)
	if !ok {
		return upgradeRoute{}, nil, false
	}
	if refusal != "" {
		diags.AddAttributeError(path.Root(nameClusterType), versionRefusal, redactDiagnosticText(refusal))
		return upgradeRoute{}, nil, false
	}
	return rt, at, true
}

func (r *clusterResource) refuseVersionChange(ctx context.Context, target clusterTarget, id string, plan, state clusterModel, private privateState, diags *diag.Diagnostics) bool {
	want, bound := plan.ClusterType.ValueString(), boundRef(state)
	change, refusal := classifyRefChange(want, bound, k0rdent.ClusterState(state.State.ValueString()))
	if change == refUpgrade {
		wantPools, d := clusterPoolsFromModel(ctx, plan.NodePool)
		diags.Append(d...)
		if diags.HasError() {
			return true
		}
		have, ok := r.settledCounts(ctx, heldCluster{r.meta.Client, target, id, heldUID(ctx, private)}, diags)
		if !ok {
			return true
		}
		if _, _, refusal, ok = r.checkRoute(ctx, target, want, bound, have, wantPools, diags); !ok {
			return true
		}
	}
	if refusal == "" {
		return false
	}
	waits := change == refRefused && waitsOnFailed(plan.OnFailed, lastFailed(ctx, private))
	diags.AddAttributeError(path.Root(nameClusterType), versionRefusal, redactDiagnosticText(refusal+sentNothing(bound, waits)))
	return true
}

type upgradeStepPlan struct {
	typeID              string
	route               upgradeRoute
	at, have, wantPools map[string]int
}

// The wait may have spent ctx's deadline, so this read gets a minute of its own.
func (r *clusterResource) recordReached(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State) bool {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	reached, found, d := r.projectAnswer(readCtx, h.target, h.get(readCtx), recordedOver(ctx, plan, st), "upgrade readback", opReadCluster, false)
	if !found || d.HasError() || st.Set(ctx, &reached).HasError() {
		return false
	}
	return reached.State.ValueString() == string(k0rdent.ClusterStateFailed)
}

// The plan's binding is unknown and its kubernetes_version is the target's, so reads take both from state.
func recordedOver(ctx context.Context, plan clusterModel, st *tfsdk.State) clusterModel {
	var recorded clusterModel
	if st.Get(ctx, &recorded).HasError() {
		return plan
	}
	plan.ClusterTypeResolved, plan.KubernetesVersion = recorded.ClusterTypeResolved, recorded.KubernetesVersion
	return plan
}
