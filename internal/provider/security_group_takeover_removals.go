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

const takeoverRuleChangeSummary = "Taking over changes rules in "

func (r *securityGroupResource) warnTakeoverRemovals(ctx context.Context, p *plannedCreate, got *securitygroup.Group, diags *diag.Diagnostics) {
	var ds diag.Diagnostics
	want := decodeModel[securityGroupModel](ctx, p.plan.Get, &ds)
	have, more := r.projectSecurityGroup(got, want)
	if ds.HasError() || more.HasError() {
		return
	}
	warnTakeoverTags(ctx, p, securityGroupKind, got.Id, want.metadata(), have.liveMetadata(), diags)
	before, after := rulesRequest(have), want.takeoverRules(have)
	for _, direction := range takeoverRuleDirections(before, after) {
		at := path.Root(direction.name)
		if !explicitTakeoverValue(ctx, p, at) {
			continue
		}
		removed, changed := changedTakeoverRules(direction.before, direction.after)
		warnTakeoverRemoval(diags, at, direction.name, securityGroupKind, got.Id, removed)
		if len(changed) > 0 {
			diags.AddAttributeWarning(at, takeoverRuleChangeSummary+direction.name, redactDiagnosticText(fmt.Sprintf(
				"Taking over the security group %q changes %s in `%s`. Copy their current settings into the configuration to keep them.",
				got.Id, quoteEach(changed), direction.name)))
		}
	}
}

type takeoverRuleDirection struct {
	name          string
	before, after []k0rdent.SecurityGroupRule
}

func takeoverRuleDirections(before, after securitygroup.Rules) [2]takeoverRuleDirection {
	return [2]takeoverRuleDirection{
		{nameIngress, before.Ingress, after.Ingress},
		{nameEgress, before.Egress, after.Egress},
	}
}

func changedTakeoverRules(before, after []k0rdent.SecurityGroupRule) (removed, changed []string) {
	remaining := slices.Clone(after)
	unmatched := make([]int, 0, len(before))
	for i, old := range before {
		j := slices.IndexFunc(remaining, func(rule k0rdent.SecurityGroupRule) bool {
			return equalTakeoverRule(old, rule)
		})
		if j < 0 {
			unmatched = append(unmatched, i)
			continue
		}
		remaining = slices.Delete(remaining, j, j+1)
	}
	for _, i := range unmatched {
		name := deref(before[i].Name)
		if name == "" {
			removed = append(removed, fmt.Sprintf("unnamed rule %d", i+1))
			continue
		}
		j := slices.IndexFunc(remaining, func(rule k0rdent.SecurityGroupRule) bool { return deref(rule.Name) == name })
		if j < 0 {
			removed = append(removed, name)
		} else {
			changed = append(changed, name)
			remaining = slices.Delete(remaining, j, j+1)
		}
	}
	return removed, changed
}

func equalTakeoverRule(a, b k0rdent.SecurityGroupRule) bool {
	return (securitygroup.Rules{Ingress: []k0rdent.SecurityGroupRule{a}}).Equal(
		securitygroup.Rules{Ingress: []k0rdent.SecurityGroupRule{b}})
}

func refuseTakeoverRuleOmissions(ds *diag.Diagnostics, before, after securitygroup.Rules) {
	for _, direction := range takeoverRuleDirections(before, after) {
		refuseDirectionOmissions(ds, direction.name, direction.before, direction.after)
	}
}

func refuseDirectionOmissions(ds *diag.Diagnostics, name string, before, after []k0rdent.SecurityGroupRule) {
	// Pair unchanged rules first. A new rule cannot omit a setting
	// from an existing rule that the configuration already keeps.
	remaining, kept := matchKeptTakeoverRules(before, after)
	for i, rule := range after {
		if kept[i] {
			continue
		}
		fields := omittedTakeoverRuleFields(rule, remaining)
		for _, field := range sortedKeys(fields) {
			at := path.Root(name).AtListIndex(i).AtName(field)
			label := "unnamed " + name + " rule"
			if ruleName := fields[field]; ruleName != "" {
				label = fmt.Sprintf("%s rule %q", name, ruleName)
			}
			ds.AddAttributeError(at, "The takeover leaves out a security group rule setting", redactDiagnosticText(fmt.Sprintf(
				"The existing %s has `%s`. Nothing was sent to update the security group. Copy the current value "+
					"into the rule and run `terraform apply` again. After the takeover succeeds, you can remove the setting, "+
					"review the change with `terraform plan`, and run `terraform apply`.",
				label, field)))
		}
	}
}

func matchKeptTakeoverRules(before, after []k0rdent.SecurityGroupRule) ([]k0rdent.SecurityGroupRule, []bool) {
	remaining := slices.Clone(before)
	kept := make([]bool, len(after))
	for i, rule := range after {
		j := slices.IndexFunc(remaining, func(old k0rdent.SecurityGroupRule) bool {
			return equalTakeoverRule(old, rule)
		})
		if j >= 0 {
			kept[i] = true
			remaining = slices.Delete(remaining, j, j+1)
		}
	}
	return remaining, kept
}

func omittedTakeoverRuleFields(rule k0rdent.SecurityGroupRule, before []k0rdent.SecurityGroupRule) map[string]string {
	fields := make(map[string]string)
	for _, old := range before {
		if !sameTakeoverRule(old, rule) {
			continue
		}
		if deref(rule.Name) == "" && deref(old.Name) != "" {
			fields["name"] = deref(old.Name)
		}
		if !securitygroup.SupportsPortRanges(rule.Protocol) {
			continue
		}
		if rule.SourcePortRange == nil && old.SourcePortRange != nil {
			fields["source_port_range"] = deref(old.Name)
		}
		if rule.DestinationPortRange == nil && old.DestinationPortRange != nil {
			fields["destination_port_range"] = deref(old.Name)
		}
	}
	return fields
}

func sameTakeoverRule(a, b k0rdent.SecurityGroupRule) bool {
	if deref(a.Name) != "" && deref(b.Name) != "" {
		return deref(a.Name) == deref(b.Name)
	}
	a.Name, b.Name = nil, nil
	a.SourcePortRange, b.SourcePortRange = nil, nil
	a.DestinationPortRange, b.DestinationPortRange = nil, nil
	return equalTakeoverRule(a, b)
}

func refusesSecurityGroupTakeover(ctx context.Context, p *plannedCreate, _ plannedID, got *securitygroup.Group) diag.Diagnostics {
	var ds diag.Diagnostics
	for _, direction := range takeoverRuleDirections(got.Rules, securitygroup.Rules{}) {
		compareTakeoverRuleOmissions(ctx, p, direction, &ds)
	}
	return ds
}

func compareTakeoverRuleOmissions(ctx context.Context, p *plannedCreate, direction takeoverRuleDirection, ds *diag.Diagnostics) {
	at := path.Root(direction.name)
	// Even with named rules, an unknown value can fail validation after
	// the old group is deleted. Compare omissions only with known rules.
	if !p.decides(ctx, at) {
		return
	}

	var planned []ruleModel
	if p.plan.GetAttribute(ctx, at, &planned).HasError() {
		p.open = true
		return
	}
	refuseDirectionOmissions(ds, direction.name, direction.before, ruleRequests(planned))
}
