package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *clusterResource) admitUpdate(ctx context.Context, req *resource.UpdateRequest, resp *resource.UpdateResponse) (u *clusterUpdate, _ context.Context, admitted bool) {
	var plan, state clusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return nil, ctx, false
	}
	if plan.AdoptOnly.ValueBool() {
		resp.Diagnostics.Append(resp.State.Set(ctx, planOverPrior(plan, state))...)
		return nil, ctx, false
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return nil, ctx, false
	}
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok {
		return nil, ctx, false
	}
	held := heldUID(ctx, req.Private)
	record := loadCreateRecord(ctx, req.Private, held)
	u = &clusterUpdate{
		r: r, req: req, resp: resp,
		h:    heldCluster{r.meta.Client, target, state.ID.ValueString(), held},
		plan: plan, state: state, observed: state,
		record: record, loaded: record,
		unconfirmed: unconfirmedClusterCreate(state, held),
	}
	u.token, u.retag = record.tokenTagStale(ctx, req.Config)
	if u.retag && u.plan.TagsAll.IsUnknown() {
		var d diag.Diagnostics
		u.plan.TagsAll, d = r.meta.defaultTags().merge(ctx, u.plan.Tags)
		if resp.Diagnostics.Append(d...); resp.Diagnostics.HasError() {
			return u, ctx, false
		}
	}
	read := u.h.nowReader(func(ctx context.Context, a clusterAnswer) (clusterNow, error) {
		if a.kind == clusterAnother || a.kind == clusterNoUID {
			return clusterNow{}, a.identityError(ctx, "read before a resend")
		}
		return a.snapshot(), nil
	})
	ctx = u.h.withResendConfirm(ctx, read, "the cluster is gone")
	return u, ctx, u.preflight(ctx) && u.admitChange(ctx)
}

func (u *clusterUpdate) preflight(ctx context.Context) bool {
	_, metadataMayChange, _ := u.plan.metadata().patch(ctx, u.state.metadata())
	if metadataMayChange || !onlyProviderSettingsChanged(u.plan, u.state) || u.unconfirmed || u.retag {
		if !u.readConfirmed(ctx, true) {
			return false
		}
		u.record.observeTag(u.observed.uid, u.remoteToken)
	}
	u.retag = u.retag && u.h.uid != "" && u.remoteToken != u.token
	u.recordObserved(ctx)
	return true
}

func (r *clusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	ctx = trackSent(ctx)
	defer sentBeforeError(ctx, &resp.Diagnostics)
	u, confirmCtx, admitted := r.admitUpdate(ctx, &req, resp)
	if u == nil {
		return
	}
	ctx = confirmCtx
	defer func() {
		if u.record != u.loaded {
			resp.Diagnostics.Append(u.record.save(ctx, resp.Private)...)
		}
	}()
	if !admitted {
		return
	}

	resumed, done := u.finishPending(ctx)
	if done {
		return
	}
	outer := ctx
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, r.meta.Wait.Timeout, &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	if u.write(ctx, outer, resumed) {
		u.readback(ctx)
	}
}

func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	if !replacementAllowed(ctx, config) {
		r.checkExistingCreate(ctx, plan, config, diags)
	}
}

func (r *clusterResource) checkExistingCreate(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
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
	found.tagged, found.keeps = true, onCreate.ValueString() == createTimeoutKeeps
	r.reportExistingCreate(ctx, plan, diags, found, a, configuredToken, adoptOnly)
}

func onlyProviderSettingsChanged(plan, state clusterModel) bool {
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), boundRef(state),
		k0rdent.ClusterState(state.State.ValueString()))
	return change == refUnchanged && plan.NodePool.Equal(state.NodePool) &&
		!securityGroupsChanged(plan, state) && !storageRaised(plan, state)
}
