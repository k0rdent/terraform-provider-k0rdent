package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func claimedSecurityGroup(meta *Meta, target clusterTarget, made createdAs, key createKey) stateRead[securitygroup.Group] {
	return claimedCreateReader(securityGroupReader(meta, target, made.id), key, made, func(g *securitygroup.Group) (string, string, string) {
		return g.Id, uidOf(g.Uid), securityGroupCreateToken(g, made.id)
	})
}

func (r *securityGroupResource) reconcileSecurityGroupClaim(ctx context.Context, target clusterTarget, id, token string, plan securityGroupModel,
	read stateRead[securitygroup.Group]) (securityGroupModel, diag.Diagnostics) {
	var ds diag.Diagnostics
	if err := securityGroupStates.awaitSettled(ctx, r.meta.Wait, securityGroupApply, read); err != nil {
		addClaimProvisionError(&ds, securityGroupKind, ResourceName(securityGroupResourceSuffix), scopedImportID(target)(id),
			"The claimed security group did not become active", err)
		return securityGroupModel{}, ds
	}
	prior, _, ds := r.readSecurityGroup(ctx, read, plan)
	if ds.HasError() {
		return prior, ds
	}
	md, changed, patchDiags := plan.metadata().patch(ctx, prior.metadata())
	ds.Append(patchDiags...)
	rules := rulesRequest(plan)
	if ds.HasError() || !changed && rules.Equal(rulesRequest(prior)) {
		return prior, ds
	}
	ctx, cancel := withTimeout(ctx, plan.Timeouts.Update, r.meta.Wait.Timeout, &ds)
	defer cancel()
	md.Tags = keepCreateToken(md.Tags, token)
	if md.Tags != nil && prior.receipt != "" {
		md.Tags = withOwnershipReceipt(md.Tags, prior.receipt)
	}
	ctx = confirmBeforeResend(ctx, requireClaimedRead(read))
	if ds.HasError() {
		return prior, ds
	}
	change := securityGroupUpdate{metadata: md, tags: freeformTags(md.Tags), rules: rules, read: read, claimed: true}
	rendered := r.patchSecurityGroup(ctx, target, id, change, &ds)
	if rendered == nil {
		return prior, ds
	}
	next, projected := r.projectSecurityGroup(rendered, plan)
	ds.Append(projected...)
	if ds.HasError() {
		return next, ds
	}
	_, differs, d := plan.metadata().patch(ctx, next.metadata())
	ds.Append(d...)
	if differs || !rulesRequest(plan).Equal(rulesRequest(next)) {
		ds.AddError("The claimed security group did not reach the planned settings", "The platform still reports different metadata or rules after the update.")
	}
	return next, ds
}
