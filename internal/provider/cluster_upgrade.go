package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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

type upgradeVersion struct {
	k0rdent.ClusterTypeVersion
	firstNumber int32
}

type upgradeVersions map[string]upgradeVersion

func indexUpgradeVersions(versions []k0rdent.ClusterTypeVersion) upgradeVersions {
	index := make(upgradeVersions, len(versions))
	for _, version := range versions {
		if version.VersionId == nil || version.Version == nil {
			continue
		}
		id := version.VersionId.String()
		entry := index[id]
		if entry.Version == nil {
			entry.firstNumber = *version.Version
		}
		entry.ClusterTypeVersion = version
		index[id] = entry
	}
	return index
}

func (byID upgradeVersions) path(boundID, targetID string) ([]k0rdent.ClusterTypeVersion, string) {
	bound, ok := byID[boundID]
	if !ok {
		return nil, fmt.Sprintf("State has the cluster bound to version id %q, which its "+
			"ClusterType does not list, so there is no telling whether %q is later.", boundID, targetID)
	}
	target, ok := byID[targetID]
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

	var steps []k0rdent.ClusterTypeVersion
	for _, v := range byID {
		if n := *v.Version; n > from && n <= to && v.Status == k0rdent.ClusterTypeVersionStatusAvailable {
			steps = append(steps, v.ClusterTypeVersion)
		}
	}
	sort.Slice(steps, func(i, j int) bool { return *steps[i].Version < *steps[j].Version })
	return steps, ""
}

type versionBounds struct {
	number int32
	pools  map[string]k0rdent.ClusterTypeNodePool
}

func upgradeBounds(number int32, nodes []k0rdent.ClusterTypeNodePool) versionBounds {
	pools := make(map[string]k0rdent.ClusterTypeNodePool, len(nodes))
	for _, node := range nodes {
		pools[node.Id] = node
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
	versions, ok := listVersions(ctx, r.meta, region, typeID, diags)
	if !ok {
		return upgradeRoute{}, "", false
	}
	index := indexUpgradeVersions(versions)
	steps, refusal := index.path(boundID, wantID)
	if len(steps) == 0 {
		return upgradeRoute{}, refusal, true
	}
	from := index[boundID]
	held, found := readVersion(ctx, r.meta, region, typeID, *from.VersionId, diags)
	if !found {
		return upgradeRoute{}, "", false
	}
	out := upgradeRoute{steps: steps, bounds: []versionBounds{upgradeBounds(from.firstNumber, held.NodePools)}}
	for _, step := range steps {
		v, found := readVersion(ctx, r.meta, region, typeID, *step.VersionId, diags)
		if !found {
			return upgradeRoute{}, "", false
		}
		number := index[step.VersionId.String()].firstNumber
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
	out := map[string]int{}
	for _, p := range a.cluster.NodePools {
		out[p.Id] = p.NodeCount
	}
	return out, true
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

func (r *clusterResource) upgrade(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	want := plan.ClusterType.ValueString()
	wantPools, d := clusterPoolsFromModel(ctx, plan.NodePool)
	diags.Append(d...)
	if diags.HasError() {
		return diags
	}
	if err := r.waitForCluster(ctx, h, "the cluster to settle before upgrading", h.reader("upgrade preflight")); err != nil {
		addWaitError(&diags, "The cluster did not settle before the upgrade", err)
		return diags
	}

	attempted := ""
	busy := &upgradeBusy{}
	for {
		bound, have, ok := r.recordPass(ctx, h, plan, st, &diags)
		if !ok {
			return diags
		}
		if change, _ := classifyRefChange(want, bound, ""); change == refUnchanged {
			up, down := poolChanges(wantPools, have)
			diags.Append(r.scaleEach(ctx, h, up, down)...)
			return diags
		}

		typeID, boundVersion := refTypeAndVersion(bound)
		if boundVersion == attempted {
			diags.AddError("The upgrade settled without changing the version",
				redactDiagnosticText(fmt.Sprintf("The platform reports the cluster `active` and still bound to %s after an "+
					"upgrade was accepted. Nothing was deleted.", bound)))
			return diags
		}
		rt, at, ok := r.replan(ctx, h.target, want, bound, have, wantPools, &diags)
		if !ok {
			return diags
		}
		step := upgradeStepPlan{typeID: typeID, route: rt, at: at, have: have, wantPools: wantPools}
		took, again := r.takeStep(ctx, h, plan, st, step, busy, &diags)
		if !took {
			return diags
		}
		if again {
			// Another run's operation was waited out and may have moved the version, so the step isn't counted.
			continue
		}
		attempted = boundVersion
	}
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

func (r *clusterResource) takeStep(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State, step upgradeStepPlan, busy *upgradeBusy, diags *diag.Diagnostics) (took, again bool) {
	now := map[string]int{}
	for pool, k := range step.at {
		if k == 0 {
			now[pool] = step.wantPools[pool]
		}
	}
	up, down := poolChanges(now, step.have)
	if diags.Append(r.scaleEach(ctx, h, up, down)...); diags.HasError() {
		r.recordReached(ctx, h, plan, st)
		return false, false
	}

	from, to := step.route.bounds[0].number, *step.route.steps[0].Version
	accepted, again, waitErr := r.upgradeStep(ctx, h, step.typeID, from, step.route.steps[0], busy, diags)
	if again {
		return true, true
	}
	if !accepted || waitErr != nil {
		failed := r.recordReached(ctx, h, plan, st)
		if waitErr != nil {
			upgradeWaitError(diags, waitErr, from, to, failed)
		}
		return false, false
	}
	return true, false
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

func upgradeWaitError(diags *diag.Diagnostics, waitErr error, from, to int32, failed bool) {
	if failed {
		addAdvisedError(diags, fmt.Sprintf("The cluster is failed at version %d of its ClusterType", from),
			fmt.Sprintf("The upgrade to version %d did not complete, and the platform reports the cluster "+
				"`failed` and still bound to version %d, which state now records. The platform does not "+
				"retry an upgrade from `failed` and has no call to resume one, so applying again can't "+
				"continue it. Nothing was deleted.", to, from), waitErr)
		return
	}
	advice := fmt.Sprintf("State records the version the platform reports, version %d unless the upgrade has "+
		"since finished. Nothing was deleted.", from)
	if errors.Is(waitErr, errWaitTimeout) {
		advice += " " + changeKeepsRunning
	}
	addAdvisedError(diags, fmt.Sprintf("The upgrade to version %d did not settle", to), advice, waitErr)
}

func (r *clusterResource) upgradeStep(ctx context.Context, h heldCluster, typeID string, from int32, next k0rdent.ClusterTypeVersion, busy *upgradeBusy, diags *diag.Diagnostics) (accepted, again bool, waitErr error) {
	up, err := r.meta.Client.UpgradeClusterWithResponse(ctx, h.target.region, h.target.project, h.id,
		k0rdent.UpgradeClusterRequest{ClusterTypeVersionId: next.VersionId})
	if err != nil {
		addAPIError(diags, opUpgradeCluster, nil, nil, err)
		return false, false, nil
	}
	if up.JSON200 == nil {
		again, state, busyErr := r.afterRefusedUpgrade(ctx, h, up, busy)
		switch {
		case again:
			return false, true, nil
		case busyErr != nil:
			var refused diag.Diagnostics
			addAPIError(&refused, opUpgradeCluster, up.HTTPResponse, up.Body, nil)
			advice := fmt.Sprintf("The platform refused the upgrade to version %d because the cluster was "+
				"`%s`, busy with another operation, so this apply waited for it to finish, and the update "+
				"timeout ran out first. This step changed nothing: the cluster is at version %d, which state "+
				"records. Nothing was deleted. Apply again once the cluster reads `active`, or raise "+
				"`timeouts.update`.", *next.Version, state, from)
			for _, d := range refused.Errors() {
				diags.AddError(d.Summary(), d.Detail()+"\n\n"+advice+"\n\n"+
					redactDiagnosticText(busyErr.Error()+requestIDLine(requestIDIn(busyErr))))
			}
			return false, false, nil
		}
		r.upgradeRefused(ctx, h, typeID, from, next, up, diags)
		return false, false, nil
	}
	noteSent(ctx, "upgrade request")
	return true, false, r.waitForCluster(ctx, h, fmt.Sprintf("the cluster to finish upgrading to version %d", *next.Version), h.reader("upgrade poll"))
}

type upgradeBusy struct {
	waits         int
	resentSettled bool
}

func (r *clusterResource) afterRefusedUpgrade(ctx context.Context, h heldCluster, up *k0rdent.UpgradeClusterResponse, busy *upgradeBusy) (again bool, state k0rdent.ClusterState, err error) {
	if up.HTTPResponse == nil || up.HTTPResponse.StatusCode != http.StatusConflict {
		return false, "", nil
	}
	var refusal *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(up.HTTPResponse, up.Body), &refusal) && refusal.Reason == "PROJECT_REGION_MISMATCH" {
		return false, "", nil
	}
	read := h.nowReader(func(_ context.Context, a clusterAnswer) (clusterNow, error) {
		if !a.accepted() {
			return clusterNow{}, nil
		}
		return a.snapshot(), nil
	})
	now, readErr := read(ctx)
	if readErr != nil {
		tflog.Debug(ctx, "could not read the cluster after a refused upgrade step, so the refusal stands",
			map[string]any{nameCluster: h.id, nameError: redactDiagnosticText(readErr.Error())})
		return false, "", nil //nolint:nilerr // the refusal is what's reported, as busyDependency does
	}
	if !now.found {
		return false, "", nil
	}
	active := now.state == k0rdent.ClusterStateActive
	if !active && !cancellable(now.state) {
		return false, "", nil
	}
	if active && busy.resentSettled {
		return false, "", nil
	}
	if pauseErr := busy.pauseBeforeRetry(ctx, r.meta.Wait, active); pauseErr != nil {
		return false, now.state, pauseErr
	}
	if active {
		busy.resentSettled = true
		tflog.Info(ctx, "the platform refused the upgrade step, and the cluster already reads active, "+
			"so it's sent once more", withRequestID(map[string]any{nameCluster: h.id}, up.HTTPResponse, up.Body))
		return true, "", nil
	}
	busy.waits++
	tflog.Info(ctx, "the platform refused the upgrade step while the cluster runs another operation, "+
		"so it's planned again once that finishes", withRequestID(map[string]any{
		nameCluster: h.id, nameState: string(now.state), nameExecution: now.execution, "waits": busy.waits,
	}, up.HTTPResponse, up.Body))
	after, err := waitForClusterOperation(ctx, r.meta.Wait, "the cluster's other operation to finish", read, nil)
	if err != nil {
		return false, now.state, err
	}
	return after.found, "", nil
}

func (b upgradeBusy) pauseBeforeRetry(ctx context.Context, cfg waitConfig, settled bool) error {
	attempt := b.waits - 1
	if settled {
		attempt = 0
	}
	if attempt < 0 {
		return nil
	}
	return sleepOrCancel(ctx, fullJitter(backoffCeiling(cfg, attempt, time.Minute)))
}

func (r *clusterResource) upgradeRefused(ctx context.Context, h heldCluster, typeID string, from int32, next k0rdent.ClusterTypeVersion, up *k0rdent.UpgradeClusterResponse, diags *diag.Diagnostics) {
	checked := k0rdent.CheckResponse(up.HTTPResponse, up.Body)
	var apiErr *k0rdent.APIError
	if !errors.As(checked, &apiErr) {
		addAPIError(diags, opUpgradeCluster, up.HTTPResponse, up.Body, nil)
		return
	}
	to := *next.Version
	unchanged := fmt.Sprintf("This step changed nothing: the cluster is at version %d, which state records.", from)
	switch apiErr.StatusCode {
	case http.StatusNotFound:
		if !apiErr.IsServiceNotFound() {
			addAdvisedError(diags, "Could not upgrade the cluster", unchanged, checked)
			return
		}
		addAdvisedError(diags, fmt.Sprintf("The platform does not find version %d under this cluster's ClusterType", to),
			"The version may have been withdrawn since the plan, so plan again. "+unchanged, checked)
	case http.StatusConflict:
		addAdvisedError(diags, "The cluster cannot be upgraded in its current state",
			"The platform admits an upgrade only from `active`. A cluster that is `creating`, "+
				"`updating` or `deleting` is busy with another change, so apply again once it settles. "+
				"A `failed` cluster can't be upgraded, and the platform has no call to retry or resume "+
				"an upgrade. "+unchanged+" Nothing was deleted.", checked)
	case http.StatusUnprocessableEntity:
		if pool, count, allows, ok := r.outsideBounds(ctx, h, typeID, to, next); ok {
			addAdvisedError(diags, fmt.Sprintf("Upgrading to version %d would put a node pool outside its bounds", to),
				fmt.Sprintf("Node pool %q has %d nodes and %s. The platform refuses an upgrade the "+
					"cluster's current node counts do not fit. Set `node_pool[%q].node_count` to a count "+
					"every version on the way allows and apply again. %s", pool, count, allows, pool, unchanged), checked)
			return
		}
		addAdvisedError(diags, fmt.Sprintf("The platform refused the upgrade to version %d", to),
			"An upgrade must name the cluster's next available version of the same ClusterType. The "+
				"version list may have changed since the plan, so plan again. "+unchanged, checked)
	case http.StatusGatewayTimeout:
		addAdvisedError(diags, fmt.Sprintf("The upgrade to version %d was staged but did not start", to),
			fmt.Sprintf("The platform recorded the target and could not start the upgrade workflow. The "+
				"cluster stays `updating` until the platform's reconciler settles it, so this provider "+
				"stopped rather than wait on a workflow that may not exist. Nothing was deleted, and state "+
				"records version %d, the version the cluster is bound to. Apply again once the cluster "+
				"reads `active`.", from), checked)
	default:
		addAPIError(diags, opUpgradeCluster, up.HTTPResponse, up.Body, nil)
	}
}

func (r *clusterResource) outsideBounds(ctx context.Context, h heldCluster, typeID string, to int32, next k0rdent.ClusterTypeVersion) (pool string, count int, allows string, ok bool) {
	var ignored diag.Diagnostics
	version, found := readVersion(ctx, r.meta, h.target.region, typeID, *next.VersionId, &ignored)
	if !found {
		return "", 0, "", false
	}
	have, found := r.settledCounts(ctx, h, &ignored)
	if !found {
		return "", 0, "", false
	}
	vb := upgradeBounds(to, version.NodePools)
	for _, pool := range sortedKeys(have) {
		if !vb.fits(pool, have[pool]) {
			return pool, have[pool], vb.allows(pool), true
		}
	}
	return "", 0, "", false
}
