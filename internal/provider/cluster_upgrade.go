package provider

import (
	"context"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func bindingMoves(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, intent clusterVersionIntent, diags *diag.Diagnostics) bool {
	var configured types.String
	var prior clusterModel
	diags.Append(plan.GetAttribute(ctx, path.Root(nameClusterType), &configured)...)
	diags.Append(state.Get(ctx, &prior)...)
	if diags.HasError() || configured.IsUnknown() {
		return true
	}
	change, _ := classifyRefChange(configured.ValueString(), boundRef(prior), "")
	return change != refUnchanged && !intent.keeps(configured.ValueString(), prior.ClusterTypeResolved.ValueString())
}

// upgrade moves the cluster to the planned version one step at a time,
// reading the route again before each. introduced is the sets admission
// dropped for pools the upgrade adds, which each step's route must still give.
func (r *clusterResource) upgrade(ctx context.Context, recording clusterRecording, added []savedPoolCount, introduced map[string]poolMetadata) diag.Diagnostics {
	h, plan := recording.h, recording.plan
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

	busy := &upgradeBusy{}
	for {
		bound, have, ok := r.recordPass(ctx, recording, added, wantPools, &diags)
		if !ok {
			return diags
		}
		if change, _ := classifyRefChange(want, bound, ""); change == refUnchanged {
			diags.Append(r.finishUpgradeScale(ctx, recording, wantPools, have)...)
			return diags
		}

		rt, at, ok := r.replan(ctx, h.target, want, bound, have, wantPools, &diags)
		if !ok || !routeGivesIntroducedSets(rt, introduced, &diags) {
			return diags
		}
		step := upgradeStepPlan{bound: bound, route: rt, at: at, have: have, wantPools: wantPools}
		reached, again := r.takeStep(ctx, recording, step, busy, &diags)
		if again {
			// Another run's operation was waited out and may have moved the version, so the step isn't counted.
			continue
		}
		if reached == "" {
			return diags
		}
		ctx = withReachedUpgradeVersion(ctx, reached)
	}
}

func withReachedUpgradeVersion(ctx context.Context, binding string) context.Context {
	base, ok := ctx.Value(clusterVersionBaseKey{}).(clusterVersionBase)
	if !ok || base.prior == "" {
		return ctx
	}
	base.reached = binding
	return context.WithValue(ctx, clusterVersionBaseKey{}, base)
}

func (r *clusterResource) recordPass(ctx context.Context, recording clusterRecording, added []savedPoolCount, want map[string]int, diags *diag.Diagnostics) (string, map[string]int, bool) {
	h, st := recording.h, recording.state
	answer := h.readUpgradePools(ctx, h.get(ctx), want)
	if base, ok := ctx.Value(clusterVersionBaseKey{}).(clusterVersionBase); ok && answer.kind == clusterSame {
		if err := base.check(ctx, *answer.cluster); err != nil {
			addStaleClusterBinding(diags, err)
			return "", nil, false
		}
	}
	reached, found, d := r.projectAnswer(ctx, answer, recording.over(ctx, answer.cluster), clusterAnswerProjection{phase: "upgrade readback", action: opReadCluster}, recording.private)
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
	live := answer.cluster.SettledSizes().ByID
	bound := reached.ClusterTypeResolved.ValueString()
	if base := upgradePoolBaseFrom(ctx); base != nil {
		base.reachedNewRef = bound != "" && bound != base.initialRef
		if err := base.check(live, scaleCheck{}); err != nil {
			diags.AddError("The saved cluster scale plan is stale", err.Error())
			return "", nil, false
		}
	}
	// Projection can carry an omitted pool forward. For pools newly managed
	// by the plan, only the live response can authorize a scale.
	for id := range recording.unadded {
		delete(have, id)
	}
	for _, pool := range added {
		delete(have, pool.id)
	}
	actual, ok := nodeCountsOf(ctx, answer, diags)
	maps.Copy(have, actual)
	return bound, have, ok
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
		at, refusal = schedulePools(have, wantPools, rt)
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
