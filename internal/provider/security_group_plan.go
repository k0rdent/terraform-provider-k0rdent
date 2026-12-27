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

func warnPlannedRules(ctx context.Context, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() {
		return
	}
	for _, direction := range []string{nameIngress, nameEgress} {
		var list types.List
		resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(direction), &list)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if len(list.Elements()) > 0 && warnUnrestrictedRule(ctx, direction, list, &resp.Diagnostics) {
			return
		}
	}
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

func (r *securityGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.names().plan(ctx, req, resp, seenCreate{})
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	_, derived := planScopedDerivedCreateID(ctx, req, resp, r.meta, securityGroupResourceSuffix)
	planOneAddress(ctx, req, resp, r.meta, projectScoped(securityGroupResourceSuffix))
	planExplicitID(ctx, req, resp, r.meta, securityGroupResourceSuffix)
	owned := string(k0rdent.SecurityGroupOwnerKindVpc)
	planTagsAllOwned(ctx, r.meta, securityGroupKind, nameOwnerKind, owned, req, resp)
	refusePlatformOwned(ctx, nameOwnerKind, owned,
		[]string{nameDisplayName, nameDescription, "tags", nameIngress, nameEgress}, req, resp)
	kind := ownedKind{kind: securityGroupKind, resourceName: ResourceName(securityGroupResourceSuffix), attribute: nameOwnerKind, configuredToken: true, derivedID: derived}
	refuseOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		got, _, _, err := securityGroupReader(r.meta, target, id)(ctx)
		if err != nil || got == nil {
			return ownedCreate{}
		}
		found := ownedCreate{found: true, importID: scopedImportID(target)(id),
			token: securityGroupCreateToken(got, id), state: stateString(got.State)}
		if got.IsVPCDefault() {
			found.owner, found.platformOwned = owned, true
		}
		return found
	}, req, resp)
	warnPlannedRules(ctx, resp)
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
		planRepair(ctx, req, resp, securityGroupKind, id, keep...)
	}
	planSettledState(ctx, securityGroupStates.settle, req, resp)
}
