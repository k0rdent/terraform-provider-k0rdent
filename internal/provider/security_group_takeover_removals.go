package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func (r *securityGroupResource) warnTakeoverRemovals(ctx context.Context, p *plannedCreate, got *securitygroup.Group, diags *diag.Diagnostics) {
	var ds diag.Diagnostics
	want := decodeModel[securityGroupModel](ctx, p.plan.Get, &ds)
	have, more := r.projectSecurityGroup(got, want)
	if ds.HasError() || more.HasError() {
		return
	}
	warnTakeoverTags(ctx, p, securityGroupKind, got.Id, want.metadata(), have.liveMetadata(), diags)
	before, after := rulesRequest(have), want.takeoverRules(have)
	for _, direction := range []struct {
		name          string
		before, after []k0rdent.SecurityGroupRule
	}{
		{nameIngress, before.Ingress, after.Ingress},
		{nameEgress, before.Egress, after.Egress},
	} {
		at := path.Root(direction.name)
		if explicitTakeoverValue(ctx, p, at) {
			warnTakeoverRemoval(diags, at, direction.name, securityGroupKind, got.Id,
				removedTakeoverRules(direction.before, direction.after))
		}
	}
}

func removedTakeoverRules(before, after []k0rdent.SecurityGroupRule) []string {
	remaining := slices.Clone(after)
	var removed []string
	for i, old := range before {
		name := deref(old.Name)
		j := slices.IndexFunc(remaining, func(rule k0rdent.SecurityGroupRule) bool {
			if name != "" {
				return name == deref(rule.Name)
			}
			return (securitygroup.Rules{Ingress: []k0rdent.SecurityGroupRule{old}}).Equal(
				securitygroup.Rules{Ingress: []k0rdent.SecurityGroupRule{rule}})
		})
		if j >= 0 {
			remaining = slices.Delete(remaining, j, j+1)
			continue
		}
		if name == "" {
			name = fmt.Sprintf("unnamed rule %d", i+1)
		}
		removed = append(removed, name)
	}
	return removed
}
