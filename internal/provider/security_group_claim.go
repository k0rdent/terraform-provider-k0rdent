package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func claimedSecurityGroup(meta *Meta, target clusterTarget, made createdAs, key createKey) stateRead[securitygroup.Group] {
	return claimedCreateReader(securityGroupReader(meta, target, made.id), key, made, func(g *securitygroup.Group) (string, string, string) {
		return g.Id, uidOf(g.Uid), securityGroupCreateToken(g, made.id)
	})
}

func (r *securityGroupResource) reconcileSecurityGroupClaim(ctx context.Context, target clusterTarget, id, token string, plan securityGroupModel,
	read stateRead[securitygroup.Group]) (securityGroupModel, diag.Diagnostics) {
	var tags map[string]any
	prior, _, ds := r.readSecurityGroup(ctx, withExactTags(read, &tags), plan)
	if ds.HasError() {
		return prior, ds
	}
	md, changed, patchDiags := plan.metadata().takeover(ctx, prior.liveMetadata())
	ds.Append(patchDiags...)
	rules := plan.takeoverRules(prior)
	warnKeptRules(&ds, nameIngress, len(plan.Ingress), len(prior.Ingress))
	warnKeptRules(&ds, nameEgress, len(plan.Egress), len(prior.Egress))
	sameRules := rules.Equal(rulesRequest(prior))
	if ds.HasError() || !changed && sameRules {
		return prior, ds
	}
	ctx, cancel := withTimeout(ctx, plan.Timeouts.Update, r.meta.Wait.Timeout, &ds)
	defer cancel()
	ctx = confirmBeforeResend(ctx, requireClaimedRead(read))
	if ds.HasError() {
		return prior, ds
	}
	change := securityGroupUpdate{metadata: md, read: read, claimed: true}
	if md.Tags != nil {
		change.tags = takeoverTags(tags, *md.Tags, token)
	}
	if !sameRules {
		change.rules = &rules
	}
	rendered := r.patchSecurityGroup(ctx, target, id, change, &ds)
	if rendered == nil {
		return prior, ds
	}
	next, projected := r.projectSecurityGroup(rendered, plan)
	ds.Append(projected...)
	if ds.HasError() {
		return next, ds
	}
	ds.Append(securityGroupClaimDiffers(ctx, plan, next)...)
	return next, ds
}

// takeoverTags is the whole map that a takeover sends for the wanted string
// tags. The group's other values stay, and so does its create token. A group
// without one gets the configured token.
func takeoverTags(live map[string]any, want map[string]string, token string) *map[string]any {
	tags := mergeGroupTags(live, tagAnswerOf(&live).tags, want)
	if createTokenOfFreeform(tags) != "" {
		return tags
	}
	return copyWithCreateToken(tags, token, any(token))
}

// takeoverRules are the rules that a takeover wants the group to have. A
// direction without a block in the configuration is left out, so it keeps the
// rules that the last read showed. The API replaces both directions at once.
func (m securityGroupModel) takeoverRules(live securityGroupModel) securitygroup.Rules {
	if len(m.Ingress) == 0 {
		m.Ingress = live.Ingress
	}
	if len(m.Egress) == 0 {
		m.Egress = live.Egress
	}
	return rulesRequest(m)
}

// warnKeptRules names a direction whose rules a takeover keeps because the
// configuration has no block for it.
func warnKeptRules(ds *diag.Diagnostics, direction string, configured, live int) {
	if configured > 0 || live == 0 {
		return
	}
	ds.AddAttributeWarning(path.Root(direction), fmt.Sprintf("The takeover keeps the security group's %s rules", direction),
		fmt.Sprintf("The configuration has no `%[1]s` block, and the security group has %[1]s rules (%[2]d). The takeover "+
			"leaves them as they are, and the plan after it shows their removal. To keep them, add them to the "+
			"configuration before you apply that plan.", direction, live))
}

func securityGroupClaimDiffers(ctx context.Context, plan, have securityGroupModel) diag.Diagnostics {
	_, differs, ds := plan.metadata().takeover(ctx, have.liveMetadata())
	if differs || !plan.takeoverRules(have).Equal(rulesRequest(have)) {
		ds.AddError("The claimed security group did not reach the planned settings", "The platform still reports different metadata or rules after the update.")
	}
	return ds
}
