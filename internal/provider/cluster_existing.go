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

func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	allowReplace := replacementAllowed(ctx, config)
	var checked diag.Diagnostics
	r.checkExistingCreate(ctx, plan, config, allowReplace, &checked)
	if target, id, ok := plannedTarget(ctx, r.meta, plan); ok {
		answer := readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
		check := poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: nameNodeCount}
		switch {
		case answer.kind == clusterGone:
			check.checkCreatePoolCounts(ctx, "", diags)
		case answer.accepted():
			check.warnExistingCreatePoolCounts(ctx, diags)
		}
	}
	if !allowReplace {
		diags.Append(checked...)
		return
	}
	appendAsWarnings(diags, checked)
}

func (r *clusterResource) checkExistingCreate(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, allowReplace bool, diags *diag.Diagnostics) {
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return
	}
	var adoptOnly types.Bool
	var onCreate types.String
	diags.Append(plan.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &adoptOnly)...)
	diags.Append(plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreate)...)
	if diags.HasError() {
		return
	}
	var a clusterAnswer
	found, ok := readPlanned(ctx, r.meta, plan, nameCluster, clusterResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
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
	found.tagged, found.keeps = true, onCreate.ValueString() == createTimeoutKeeps
	if configuredToken.IsUnknown() {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The create token for cluster %q isn't known at plan time", id),
			"If this plan lists a create for it, applying requires the original token before it can adopt. If it lists a replace, check the order. "+found.replacementAdvice())
		return
	}
	if matchesCreateToken(configuredToken.ValueString(), token) {
		found.warnTokenMatch(diags, adoptOnly.ValueBool())
		return
	}
	if adoptOnly.ValueBool() {
		found.refuseAdopt(diags, token, false)
		return
	}
	if token == "" && a.uid != "" && wasDropped(id, a.uid) {
		found.warnReusedID(diags, configuredToken.IsNull())
		return
	}
	if !configuredToken.IsNull() {
		if token == "" {
			found.refuseTokenMismatch(diags)
		} else {
			found.warnTokenMismatch(diags)
		}
		return
	}
	if token != "" {
		found.warnReplacing(diags)
		return
	}
	warnOrRefuseUnowned(found, allowReplace, diags)
}

func warnOrRefuseUnowned(found existing, allowReplace bool, diags *diag.Diagnostics) {
	if allowReplace {
		found.warnUnownedReplacement(diags)
		return
	}
	found.refuse(diags)
}

func reportClusterReplacement(h heldCluster, prior clusterModel, record createRecord, a clusterAnswer, ds *diag.Diagnostics) {
	importAdvice := !record.recoversUnattended(prior.OnCreateTimeout) ||
		record.TokenSent && !record.matchesToken(createTokenOf(presentMap(a.cluster.Tags)))
	detail := fmt.Sprintf(replacedObjectDetail, nameCluster, h.id, h.uid, nameCluster, a.uid) +
		"State keeps the original UID. Terraform won't change or delete the other cluster."
	if importAdvice && !prior.AdoptOnly.ValueBool() {
		detail += " To manage the other cluster, remove the old row from state and import it."
	}
	ds.AddWarning(fmt.Sprintf("The cluster %q is another cluster now", h.id), detail)
}

func (h heldCluster) confirmAdoption(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse, plan, state clusterModel) {
	ctx = watchPin(ctx, clusterPin(ctx, req.Private, h, state))
	token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics)
	live := h.get(ctx)
	if !confirmClusterClaim(ctx, h, live, token.ValueString(), &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	record := loadCreateRecord(ctx, req.Private, h.uid)
	if live.snapshot().confirmsCreate(h.uid, record.executionForSuccess(ctx, req.Private)) {
		resp.Diagnostics.Append(record.saveSuccess(ctx, resp.Private)...)
	}
	if stateString(live.cluster.State) == failedState {
		resp.Diagnostics.AddWarning("The adopted cluster is failed", "No create request was sent. Check the failed operation before using this cluster.")
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, planOverPrior(plan, state))...)
}

func (r *clusterResource) names() nameView {
	v := viewNames(projectScoped(clusterResourceSuffix), r.meta, clusterReadStates, func(at plannedID) stateRead[cluster.Observation] {
		return heldCluster{client: r.meta.Client, target: at.target(), id: at.id}.reader("read before a replacement")
	}, func(_ plannedID, c *cluster.Observation) createLookup {
		return clusterAnswer{cluster: c, uid: uidOf(c.Uid)}.lookup()
	})
	v.tagged = true
	return comparing(v, clusterReadStates, comparison[cluster.Observation]{r.refusesTakeover, r.takeoverSettings})
}

// refusesTakeover compares what confirmInputs compares, and then what the
// update after it refuses. It can't share classifyRefChange, because this plan
// writes private data.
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
			same = r.claimSSHMatches(ctx, have, users)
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

// refusesPools compares the node counts, and the way to the configured version
// if the cluster is on another one. The plan shows the nodes that a takeover
// removes, so fewer nodes are no reason to refuse.
func (r *clusterResource) refusesPools(ctx context.Context, p *plannedCreate, at plannedID, got *cluster.Observation, upgrades bool, ds *diag.Diagnostics) {
	counts, known := configuredPoolCounts(ctx, p.config, nameNodeCount)
	if !known || !p.decides(ctx, path.Root(nameClusterType)) {
		p.open = true
		return
	}
	live, bound := got.SettledSizes().ByID, deref(got.ClusterType)
	want, have := writtenPoolSizes(counts, ds), writtenPoolSizes(live, ds)
	if r.guardsEmptyPoolScale() && r.refusePoolGrowth(want, have, ds, "Apply refuses before changing the cluster.") || ds.HasError() {
		return
	}
	if !upgrades {
		refusePoolBounds(ctx, r.meta, at.region, bound, counts, live, nameNodeCount, ds)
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
