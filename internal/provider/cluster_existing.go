package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// refuseExisting checks for conflicts and returns an empty seenCreate.
// ModifyPlan calls found separately before classifying an upgrade, while it
// can still write private data.
func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) seenCreate {
	r.checkExistingCreate(ctx, plan, config, diags)
	if target, id, ok := plannedTarget(ctx, r.meta, plan); ok {
		answer := readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
		check := poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: nameNodeCount}
		switch {
		case answer.kind == clusterGone:
			check.checkCreatePoolCounts(ctx, "", diags)
			warnRefusedClusterType(ctx, plan, diags)
		case answer.accepted():
			check.warnExistingCreatePoolCounts(ctx, diags)
		}
	}
	return seenCreate{}
}

func (r *clusterResource) names() nameView {
	v := viewNames(projectScoped(clusterResourceSuffix), r.meta, clusterReadStates, func(at plannedID) stateRead[cluster.Observation] {
		return heldCluster{client: r.meta.Client, target: at.target(), id: at.id}.reader("read before a replacement")
	}, func(_ plannedID, c *cluster.Observation) createLookup {
		return clusterAnswer{cluster: c, uid: uidOf(c.Uid)}.lookup()
	})
	v.tagged = true
	v.unfit = func(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) createRefusal {
		return refusalOf(r.createRefusals(ctx, plan, config))
	}
	v.needs, v.unmet = r.replacementNeeds, r.unmetReplacement
	v.references = []string{nameClusterType, nameSecurityGroups}
	v.unmetAtApply = r.unmetReplacementAtApply
	v.planTakeover = takeoverWarnings(r.warnTakeoverRemovals)
	return comparing(v, clusterReadStates, comparison[cluster.Observation]{r.refusesTakeover, r.takeoverSettings})
}

// refusesTakeover checks the cluster type and SSH users as confirmInputs does.
// For a cluster that hasn't failed, it also checks storage and pool changes
// before adoption.
func (r *clusterResource) refusesTakeover(ctx context.Context, p *plannedCreate, at plannedID, got *cluster.Observation) (ds diag.Diagnostics) {
	var failed diag.Diagnostics
	want := decodeModel[clusterModel](ctx, p.plan.Get, &failed)
	if failed.HasError() {
		p.open = true
		return nil
	}
	bound, asked := deref(got.ClusterType), want.ClusterType.ValueString()
	sameVersion := clusterTypeRefEquivalent(asked, bound) != refMismatch
	settings := []fixedSetting{{path.Root(nameClusterType), bound != "" && (sameVersion || sameClusterType(asked, bound))}}
	if users, known := p.sshUsers(ctx, want.SSHAccess); known {
		have, err := r.meta.sshAccessScope().Client.ListClusterSshAccess(ctx, at.region, at.project, at.id)
		same := sshAccessRouteMissing(err)
		if err == nil {
			same, _ = r.claimSSHMatches(ctx, have, users)
		}
		settings = append(settings, fixedSetting{path.Root(nameSSHAccess), same})
	}
	refuseDifferentSettings(&ds, nameCluster, p.decided(ctx, settings...)...)
	// `on_failed = "keep"` records a failed cluster as it is.
	if ds.HasError() || stateString(got.State) == failedState {
		return ds
	}
	if at := path.Root("storage_ceiling_gib"); p.decides(ctx, at) && lowered(storageCeilingOf(got), want.StorageCeilingGiB) {
		addLoweredCeilingError(&ds, storageCeilingOf(got).ValueInt64(), want.StorageCeilingGiB.ValueInt64())
	}
	r.refusesPools(ctx, p, at, got, !sameVersion, &ds)
	return ds
}

// refusesPools compares node counts and checks the upgrade path if the cluster
// version differs from the configured version. The plan shows which nodes
// adoption would remove, so a lower target count alone doesn't block adoption.
func (r *clusterResource) refusesPools(ctx context.Context, p *plannedCreate, at plannedID, got *cluster.Observation, upgrades bool, ds *diag.Diagnostics) {
	counts, known := configuredPoolCounts(ctx, p.config, nameNodeCount)
	if !known || !p.decides(ctx, path.Root(nameClusterType)) {
		p.open = true
		return
	}
	live, bound := got.SettledSizes().ByID, deref(got.ClusterType)
	want, have := writtenPoolSizes(counts, ds), writtenPoolSizes(live, ds)
	if ds.HasError() {
		return
	}
	if !upgrades {
		ds.Append(refusePoolBounds(ctx, r.meta, at.region, bound, poolResizeCounts{want: counts, have: live}, nameNodeCount, false)...)
		return
	}
	asked, _ := knownPlanString(ctx, p.plan, nameClusterType)
	var unread diag.Diagnostics
	_, _, refusal, ok := r.checkRoute(ctx, at.target(), asked, bound, have, want, &unread)
	switch {
	case !ok:
		p.open = true
	case refusal != "":
		ds.AddAttributeError(path.Root(nameClusterType), versionRefusal, redactDiagnosticText(refusal))
	}
}

func writtenPoolSizes(counts map[string]int64, ds *diag.Diagnostics) map[string]int {
	out := make(map[string]int, len(counts))
	for id, count := range counts {
		if n, ok := clusterPoolSizeForWrite(id, count, ds); ok {
			out[id] = n
		}
	}
	return out
}

func storageCeilingOf(got *cluster.Observation) types.Int64 {
	if got.Storage == nil {
		return types.Int64Null()
	}
	return types.Int64Value(got.Storage.CeilingGiB)
}

func (r *clusterResource) takeoverSettings(ctx context.Context, at plannedID, got *cluster.Observation, users bool) (any, error) {
	var access any
	if users {
		have, err := r.meta.sshAccessScope().Client.ListClusterSshAccess(ctx, at.region, at.project, at.id)
		if err != nil && !sshAccessRouteMissing(err) {
			return nil, err
		}
		access = r.liveUsers(ctx, have)
	}
	return []any{got.ClusterType, storageCeilingOf(got).ValueInt64(), got.SettledSizes().ByID, access}, nil
}

// found is the cluster under a create's name. guardPlan warns about it later,
// from the same read.
func (r *clusterResource) found(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (seen seenCreate) {
	target, id, ok := plannedTarget(ctx, r.meta, resp.Plan)
	if !ok || !isCreatePlan(req, resp) || resp.Diagnostics.HasError() {
		return seen
	}
	a := readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
	if !a.accepted() || goingAway(stateString(a.cluster.State)) {
		return seen
	}
	key, known := plannedKey(ctx, req.Config, id, false, true, &resp.Diagnostics)
	live := a.lookup()
	live.object = a.cluster
	return seenCreate{key: key, undecided: !known, live: live, importID: scopedImportID(target)(id)}
}

func warnUnknownClusterKey(id string, configuredToken types.String, advice string, diags *diag.Diagnostics) {
	unknown := "The create token"
	if !configuredToken.IsUnknown() {
		unknown = "The `adopt_uid`"
	}
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("%s for cluster %q isn't known at plan time", unknown, id),
		"If this plan lists a create for it, the apply takes the cluster over only if `create_token` turns out to be the cluster's own, or if `adopt_uid` is its UID and the cluster has no other token.\n\n"+advice)
}

func (r *clusterResource) checkExistingCreate(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return
	}
	var onCreate types.String
	diags.Append(plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreate)...)
	if diags.HasError() {
		return
	}
	var a clusterAnswer
	found, ok := readPlanned(ctx, r.meta, plan, nameCluster, func(target clusterTarget, id string) (string, bool, error) {
		a = readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
		if !a.accepted() {
			return "", false, a.transport
		}
		return stateString(a.cluster.State), true, nil
	})
	if !ok {
		return
	}
	id, token := found.id, createTokenOf(presentMap(a.cluster.Tags))
	found.keeps = onCreate.ValueString() == createTimeoutKeeps
	key, known := plannedKey(ctx, config, id, false, true, diags)
	if diags.HasError() {
		return
	}
	if !known {
		warnUnknownClusterKey(id, configuredToken, movedAdvice(nameCluster, key.from.needsStateRM(a.uid))+"\n\n"+found.replacementAdvice(), diags)
		return
	}
	found.key, found.live = key, createLookup{found: true, uid: a.uid, token: token, state: found.state}
	switch ours := key.proves(id, found.live) != ""; {
	case ours && found.state == failedState:
		foundObject{kind: nameCluster, key: key, live: found.live}.warn(diags)
	case ours:
		found.warnTokenMatch(diags)
	case token == "" && a.uid != "" && wasDropped(id, a.uid):
		found.warnReusedID(diags)
	case !configuredToken.IsNull():
		found.warnTokenMismatch(diags)
	case token != "":
		found.warnReplacing(diags)
	default:
		found.warnUnownedReplacement(diags)
	}
}

// reportClusterReplacement says why a refresh drops the row, and remembers the
// other cluster for the plan.
func reportClusterReplacement(h heldCluster, a clusterAnswer, ds *diag.Diagnostics) {
	ds.AddWarning(fmt.Sprintf("The cluster %q is another cluster now", h.id),
		fmt.Sprintf(replacedObjectDetail, nameCluster, h.id, h.uid, nameCluster, a.uid)+
			"The old row was dropped from state in the refresh result, and nothing was sent to the replacement. "+
			"A destroy can report no changes while the replacement keeps running. Run `terraform plan` before a destroy and look for this warning. "+
			"The guide \"Known limitations\" says how to manage or remove the replacement.")
	droppedFor.Store(foundInstead{h.id, a.uid}, h.uid)
}

func (h heldCluster) confirmAdoption(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse, plan, state clusterModel) {
	ctx = watchPin(ctx, heldPin(ctx, req.Private, h.target, h.id, h.uid))
	live := h.get(ctx)
	record := loadCreateRecord(ctx, req.Private, h.uid)
	if live.kind == clusterGone && state.State.ValueString() == stateDeleting && record.failed() {
		// The interrupted delete finished after the plan. Keep the row until
		// the destroy refresh, which drops it if the old UID is gone.
		resp.Diagnostics.Append(resp.State.Set(ctx, planOverPrior(plan, state))...)
		return
	}
	if live.kind != clusterSame {
		if live.kind == clusterUnreadable {
			addAPIError(&resp.Diagnostics, opReadCluster, live.response, live.raw, live.transport)
		} else {
			addClusterIdentityError(ctx, &resp.Diagnostics)
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	resp.Diagnostics.Append(restoreUID(ctx, h.uid, resp.Private)...)
	record.observeTag(h.uid, createTokenOf(presentMap(live.cluster.Tags)))
	if live.snapshot().confirmsCreate(h.uid, record.executionForSuccess(ctx, req.Private)) {
		resp.Diagnostics.Append(record.saveSuccess(ctx, resp.Private)...)
	} else {
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}
	if stateString(live.cluster.State) == failedState {
		resp.Diagnostics.AddWarning("The adopted cluster is failed", "No create request was sent. Check the failed operation before using this cluster.")
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, planOverPrior(plan, state))...)
}
