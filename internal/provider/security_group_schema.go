package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func ruleAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		nameAction: schema.StringAttribute{
			Required: true,
			MarkdownDescription: enumProse(k0rdent.SecurityGroupRuleActionValues()) +
				". Lowercase: an uppercase spelling is rejected, not normalised.",
			Validators: []validator.String{oneOfEnum(k0rdent.SecurityGroupRuleActionValues())},
		},
		nameProtocol: schema.StringAttribute{
			Required: true,
			MarkdownDescription: enumProse(k0rdent.SecurityGroupRuleProtocolValues()) + ". `icmp6` is distinct from " +
				"`icmp`: a rule written for one does not match the other. Only `tcp` and `udp` " +
				"may carry ports.",
			Validators: []validator.String{oneOfEnum(k0rdent.SecurityGroupRuleProtocolValues())},
		},
		"source_prefix": schema.StringAttribute{
			Required: true,
			MarkdownDescription: "Source range in CIDR notation, with host bits zero. Both prefixes are required. Use " +
				"`0.0.0.0/0` or `::/0` on a side the rule leaves unrestricted.",
			Validators: []validator.String{cidrHostBitsZero},
		},
		"destination_prefix": schema.StringAttribute{
			Required:            true,
			MarkdownDescription: "Destination range in CIDR notation. See `source_prefix`.",
			Validators:          []validator.String{cidrHostBitsZero},
		},
		"source_port_range": schema.StringAttribute{
			Optional: true,
			MarkdownDescription: "A single port (`\"80\"`) or an inclusive range (`\"80-81\"`), as a " +
				"string. Omit it to match any source port. Valid only on `tcp` and `udp`.",
			Validators: []validator.String{portRange},
		},
		"destination_port_range": schema.StringAttribute{
			Optional:            true,
			MarkdownDescription: "As `source_port_range`, for the destination side.",
			Validators:          []validator.String{portRange},
		},
		"name": schema.StringAttribute{
			Optional: true,
			MarkdownDescription: fmt.Sprintf("A label for the rule. Free text, not unique, and not used for "+
				"ordering: position in the list is the only ordering signal. At most %d characters.",
				k0rdent.SecurityGroupRuleNameMaxLength),
			Validators: []validator.String{stringvalidator.LengthAtMost(k0rdent.SecurityGroupRuleNameMaxLength)},
		},
	}
}

func (r *securityGroupResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[securityGroupResourceSuffix].version(),
		MarkdownDescription: "A named, ordered set of CIDR filter rules, applied to the instances of " +
			"whatever it is attached to.\n\n" +
			"This is the platform's nearest thing to an address allowlist. It filters node " +
			"interfaces, not the Kubernetes API endpoint, and there is no allowlist for that " +
			"endpoint on the public API today.\n\n" +
			"Rules are evaluated first-match in list order, and ingress and egress are " +
			"independent. Only a VPC on the `nico` fabric backend can carry security groups.\n\n" +
			"The platform adds no rules to a group. On the `nico` fabric, traffic that no rule " +
			"permits is denied, in both directions. Rules the operator sets for the site are " +
			"checked before the group's, so a site permit or deny wins over the group. Replies to " +
			"a connection a node opened through a stateful egress rule are let back in. A change " +
			"can take up to a few minutes to reach the nodes, and the cluster's Kubernetes API " +
			"address isn't filtered at all.\n\n" +
			"The platform refuses to delete a group that is still attached, for example through a cluster's " +
			"`security_groups`. Terraform deletes the group before it updates the cluster, so removing both " +
			"in one apply fails with `409`. Detach the group in one apply and delete it in the next. Or set " +
			"`create_before_destroy = true` in the group's `lifecycle` block and apply that before you remove " +
			"the group and its reference together.\n\n" +
			"Requires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: createUpdateDeleteTimeouts(ctx),
			nameIngress: schema.ListNestedBlock{
				MarkdownDescription: ingressRulesDescription,
				NestedObject:        schema.NestedBlockObject{Attributes: ruleAttributes()},
			},
			nameEgress: schema.ListNestedBlock{
				MarkdownDescription: egressRulesDescription,
				NestedObject:        schema.NestedBlockObject{Attributes: ruleAttributes()},
			},
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:               regionAttribute(),
			nameProject:              projectAttribute(),
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("security group"),
			adoptUIDAttribute:        adoptUIDSchemaAttribute(securityGroupKind, true),
			createTokenAttribute:     withRecoveryText(durableCreateTokenAttribute("security group"), securityGroupRecoveryText),
			"id": derivableIDAttribute("Group name, unique in the project among live groups. Set it, or set `create_token` and " +
				"the provider derives it, the same on every retry.\n\nA group " +
				"keeps its name while deletion is in progress. The platform returns HTTP 409 if you try to create " +
				"another group with the same `id` before deletion finishes."),
			nameDisplayName: metadataStringAttribute("Human-friendly name. Free text, not unique."),
			nameDescription: metadataStringAttribute(descFreeForm),
			"tags": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels. Terraform owns the string tags, and the next apply removes one set another way. " +
					"A tag whose value isn't a string stays, with a warning. The API accepts freeform JSON tag values. A Terraform map has one element " +
					"type. This schema uses strings because every API value can round-trip through a string.",
				Validators: tagValidators(),
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),
			nameRuleCount: schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "Rules in the group, ingress plus egress, as the platform counts " +
					"them. A write is refused when it would push this above 256.",
				PlanModifiers: []planmodifier.Int64{ruleCount{"Planned as the number of `ingress` and `egress` rules."}},
			},
			nameOwnerKind: computedStringUseStateForUnknown("Set to `vpc` when the platform owns this group rather than the " +
				"tenant: a VPC's DEFAULT group. Such a group cannot be modified or deleted, " +
				"so a value here means this resource cannot manage what it is pointed at."),
			nameState:    computedResourceString(descLifecycleState),
			"uid":        uidAttribute(securityGroupStates.name),
			nameSelfLink: computedStringUseStateForUnknown("Platform-defined reference to this group."),
		},
	}
	describeReplacement(&resp.Schema, securityGroupKind, &resp.Diagnostics)
}

const (
	ingressRulesDescription = "Rules filtering traffic arriving at the instance, in evaluation order."
	egressRulesDescription  = "Rules filtering traffic leaving the instance, in evaluation order.\n\nRules are stateless by " +
		"default. On the `nico` fabric, an egress `tcp` or `udp` rule with a `destination_port_range` and no " +
		"`source_port_range` is stateful. Return traffic for that rule needs no matching ingress rule. " +
		"It is a property of the enforcement and is not reported back, so nothing in this schema can " +
		"show it."
)
