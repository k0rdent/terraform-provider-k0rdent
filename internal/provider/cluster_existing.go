package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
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
