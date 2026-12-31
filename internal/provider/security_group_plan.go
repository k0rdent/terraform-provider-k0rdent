package provider

import (
	"context"
	"fmt"
	"maps"
	"net/netip"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func (r *securityGroupResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	for _, direction := range []string{nameIngress, nameEgress} {
		var list types.List
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(direction), &list)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if list.IsUnknown() {
			continue
		}
		var rules []ruleModel
		resp.Diagnostics.Append(list.ElementsAs(ctx, &rules, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
		for i, rule := range rules {
			validateSecurityRulePorts(path.Root(direction).AtListIndex(i), rule, &resp.Diagnostics)
		}
	}
}

func validateSecurityRulePorts(where path.Path, rule ruleModel, diags *diag.Diagnostics) {
	protocol := rule.Protocol.ValueString()
	if protocol == "" || securitygroup.SupportsPortRanges(k0rdent.SecurityGroupRuleProtocol(protocol)) {
		return
	}
	validateSecurityRulePort(where, "source_port_range", rule.SourcePortRange, protocol, diags)
	validateSecurityRulePort(where, "destination_port_range", rule.DestinationPortRange, protocol, diags)
}

func validateSecurityRulePort(where path.Path, name string, value types.String, protocol string, diags *diag.Diagnostics) {
	if value.IsNull() || value.IsUnknown() {
		return
	}
	diags.AddAttributeError(
		where.AtName(name),
		"Ports cannot be set on this protocol",
		fmt.Sprintf("`%s` is set on a rule whose protocol is %q. Only `tcp` and `udp` "+
			"carry ports; the platform rejects the rest rather than ignoring the "+
			"range, because a rule that reads as port-scoped but is not would be a "+
			"security surprise.", name, protocol),
	)
}

// planGroupRepair plans to resend the failed group's rules if state previously
// recorded that the group was ready.
func planGroupRepair(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, id string, keep ...string) {
	if priorState(ctx, req.State) != failedState || !unfinishedFailure(ctx, req.Private) {
		planRepair(ctx, req, resp, securityGroupKind, id, keep...)
		return
	}
	if !resp.Plan.Raw.IsNull() && len(resp.RequiresReplace) == 0 {
		warnUnprovenFailure(&resp.Diagnostics, securityGroupKind, id, ResourceName(securityGroupResourceSuffix))
		planWaitOn(ctx, req, resp, failedState, keep...)
	}
}

func warnPlannedRules(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() {
		return
	}
	empty := true
	for _, direction := range []string{nameIngress, nameEgress} {
		var list types.List
		resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(direction), &list)...)
		if resp.Diagnostics.HasError() {
			return
		}
		empty = empty && !list.IsUnknown() && len(list.Elements()) == 0
		if len(list.Elements()) > 0 && warnUnrestrictedRule(ctx, direction, list, &resp.Diagnostics) {
			return
		}
	}
	if !empty {
		return
	}
	replacements, _ := plannedReplacements(ctx, req, resp)
	if req.State.Raw.IsNull() || len(replacements) > 0 || hadSecurityGroupRules(ctx, req.State, &resp.Diagnostics) {
		resp.Diagnostics.AddWarning("Security group has no rules",
			"The platform can report a group with no rules as failed. Add at least one `ingress` or `egress` rule.")
	}
}

func hadSecurityGroupRules(ctx context.Context, prior tfsdk.State, diags *diag.Diagnostics) bool {
	for _, direction := range []string{nameIngress, nameEgress} {
		var rules types.List
		diags.Append(prior.GetAttribute(ctx, path.Root(direction), &rules)...)
		if diags.HasError() {
			return false
		}
		if len(rules.Elements()) > 0 {
			return true
		}
	}
	return false
}

func warnCrossDirectionRuleNames(ctx context.Context, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}
	ingress := plannedRuleNames(ctx, resp, nameIngress)
	egress := plannedRuleNames(ctx, resp, nameEgress)
	maps.DeleteFunc(egress, func(name string, _ struct{}) bool {
		_, found := ingress[name]
		return !found
	})
	if len(egress) > 0 {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameEgress), "Security group rule names overlap",
			redactDiagnosticText(fmt.Sprintf("Both ingress and egress use these names: %q. "+
				"NICo can fail to apply rules with shared names. Use distinct names across directions.", sortedKeys(egress))))
	}
}

func plannedRuleNames(ctx context.Context, resp *resource.ModifyPlanResponse, direction string) map[string]struct{} {
	var rules types.List
	if resp.Plan.GetAttribute(ctx, path.Root(direction), &rules).HasError() {
		return nil
	}
	names := make(map[string]struct{}, len(rules.Elements()))
	for i := range rules.Elements() {
		var name types.String
		if resp.Plan.GetAttribute(ctx, path.Root(direction).AtListIndex(i).AtName("name"), &name).HasError() {
			continue
		}
		if value := name.ValueString(); value != "" {
			names[value] = struct{}{}
		}
	}
	return names
}

func warnUnrestrictedRule(ctx context.Context, direction string, list types.List, diags *diag.Diagnostics) bool {
	var rules []ruleModel
	diags.Append(list.ElementsAs(ctx, &rules, false)...)
	for i, rule := range rules {
		if rule.Action.ValueString() == "permit" && rule.Protocol.ValueString() == "any" &&
			allAddresses(rule.SourcePrefix) && allAddresses(rule.DestinationPrefix) {
			diags.AddAttributeWarning(path.Root(direction).AtListIndex(i),
				"Unrestricted security group rule",
				"This rule permits all protocols from any source to any destination. Limit the prefixes or protocol to the traffic you need.")
			return true
		}
	}
	return false
}

func allAddresses(value types.String) bool {
	prefix, err := netip.ParsePrefix(value.ValueString())
	return err == nil && prefix.Bits() == 0
}

// warnKeptPlannedRules calls warnKeptRules for each known list of rules. If
// the list is unknown, apply can warn once it knows the configuration
// omitted those rules.
func warnKeptPlannedRules(ctx context.Context, plan tfsdk.Plan, live securitygroup.Rules, diags *diag.Diagnostics) {
	count := map[string]int{nameIngress: len(live.Ingress), nameEgress: len(live.Egress)}
	for _, direction := range []string{nameIngress, nameEgress} {
		var blocks types.List
		if plan.GetAttribute(ctx, path.Root(direction), &blocks).HasError() || blocks.IsUnknown() {
			continue
		}
		warnKeptRules(diags, direction, len(blocks.Elements()), count[direction])
	}
}

func (r *securityGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer settleRow(ctx, r.meta, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	target, derived := planScopedID(ctx, req, resp, r.meta, projectScoped(securityGroupResourceSuffix))
	owned := string(k0rdent.SecurityGroupOwnerKindVpc)
	planTagsAllOwned(ctx, r.meta, securityGroupKind, nameOwnerKind, owned, req, resp)
	refusePlatformOwned(ctx, nameOwnerKind, owned,
		[]string{nameDisplayName, nameDescription, "tags", nameIngress, nameEgress}, req, resp)
	kind := ownedKind{kind: securityGroupKind, attribute: nameOwnerKind, derivedID: derived,
		takes: "Apply adopts the security group and updates the rules, display name, description and tags that the configuration sets."}
	names := r.names()
	look := names.under("")
	seen := warnOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		found := look(ctx, target, id)
		if got, isGroup := found.object.(*securitygroup.Group); isGroup && got != nil {
			found.taken = func(diags *diag.Diagnostics) { warnKeptPlannedRules(ctx, resp.Plan, got.Rules, diags) }
		}
		return found
	}, req, resp)
	planTakeoverTagsAll(ctx, r.meta, req, resp, seen)
	names.plan(ctx, req, resp, seen)
	r.createPlace(target).planLeftovers(ctx, req, resp)
	warnPlannedRules(ctx, req, resp)
	warnCrossDirectionRuleNames(ctx, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameOwnerKind), types.StringNull())...)
	}

	var keep []string
	if _, platform := platformOwner(ctx, nameOwnerKind, owned, req.State); !platform {
		keep, _ = resumeTagFields(ctx, req, resp)
	}
	planResume(ctx, req, resp, keep...)
	if _, platform := platformOwner(ctx, nameOwnerKind, owned, req.State); !platform {
		id, _ := knownPlanString(ctx, tfsdk.Plan(req.State), "id")
		planGroupRepair(ctx, req, resp, id, keep...)
	}
	planSettledState(ctx, securityGroupStates.settle, req, resp)
}
