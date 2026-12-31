package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

type securityGroupResource struct {
	resourceConfig
	scopedResource[securityGroupModel, securitygroup.Group]
}

type securityGroupModel struct {
	UID             types.String `tfsdk:"uid"`
	settlement      createSettlement
	ID              types.String   `tfsdk:"id"`
	CreateToken     types.String   `tfsdk:"create_token"`
	AdoptUID        types.String   `tfsdk:"adopt_uid"`
	Region          types.String   `tfsdk:"region"`
	Project         types.String   `tfsdk:"project"`
	DisplayName     types.String   `tfsdk:"display_name"`
	Description     types.String   `tfsdk:"description"`
	Tags            types.Map      `tfsdk:"tags"`
	TagsAll         types.Map      `tfsdk:"tags_all"`
	Ingress         []ruleModel    `tfsdk:"ingress"`
	Egress          []ruleModel    `tfsdk:"egress"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	OnCreateTimeout types.String   `tfsdk:"on_create_timeout"`
	securityGroupReadFields

	createToken string
	// liveTags are the string tags of the group that was read.
	liveTags types.Map
}

func (m securityGroupModel) metadata() tenantMetadata {
	return taggedMetadata(m.DisplayName, m.Description, m.Tags, m.TagsAll)
}

// liveMetadata is what the platform has. If none of the group's tags is a
// string, metadata() shows the configured tags in their place.
func (m securityGroupModel) liveMetadata() tenantMetadata {
	return taggedMetadata(m.DisplayName, m.Description, m.liveTags, m.liveTags)
}

type ruleModel struct {
	Name                 types.String `tfsdk:"name"`
	Action               types.String `tfsdk:"action"`
	Protocol             types.String `tfsdk:"protocol"`
	SourcePrefix         types.String `tfsdk:"source_prefix"`
	DestinationPrefix    types.String `tfsdk:"destination_prefix"`
	SourcePortRange      types.String `tfsdk:"source_port_range"`
	DestinationPortRange types.String `tfsdk:"destination_port_range"`
}

const (
	securityGroupSettleFailure = "The security group did not settle after the change"
	securityGroupRecoveryText  = "Recovering the security group updates `display_name`, `description`, `tags` and " +
		"the `ingress` and `egress` rules to the configuration. What the configuration leaves out stays, including the " +
		"rules of a direction without blocks, and the next plan shows its removal. Recovery fails if the platform doesn't report those " +
		"values as planned afterward. The plan refuses a VPC's default group, which the platform owns."
)

func securityGroupCreateToken(found *securitygroup.Group, id string) string {
	if found.Id != id || found.IsVPCDefault() {
		return ""
	}
	return createTokenOfFreeform(presentMap(found.Tags))
}

func (m securityGroupModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement}
}

func (r *securityGroupResource) readSecurityGroup(ctx context.Context, read stateRead[securitygroup.Group], prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, securityGroupKind, read)
	if got == nil {
		return securityGroupModel{}, false, diags
	}
	out, d := r.projectSecurityGroup(got, prior)
	diags.Append(d...)
	return out, true, diags
}

func (r *securityGroupResource) projectSecurityGroup(got *securitygroup.Group, prior securityGroupModel) (securityGroupModel, diag.Diagnostics) {
	out, diags := securityGroupState(*got, prior, r.meta.defaultTags())
	out.settlement = observedSettlement(securityGroupStates, *got)
	out.UID = uidValue(got.Uid)
	out.createToken = securityGroupCreateToken(got, got.Id)
	out.liveTags = types.MapValueMust(types.StringType, mapElements(tagAnswerOfRequired(got.Tags).tags))
	return out, diags
}

var securityGroupStates = stateKind[securitygroup.Group]{
	name:     securityGroupKind,
	resource: securityGroupResourceSuffix,
	uid:      func(g securitygroup.Group) string { return uidOf(g.Uid) },
	// The contract answers 204 here, but a 409 is read too.
	deleting: string(k0rdent.SecurityGroupStateDeleting),
	busy:     []string{string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)},
	state: func(g securitygroup.Group) (string, bool) {
		return stateString(g.State), stateString(g.State) != ""
	},
	detail: func(g securitygroup.Group) string { return stateDetail(g.StatusReason, "") },
	settle: networkSettleTable(
		k0rdent.SecurityGroupStateActive, k0rdent.SecurityGroupStateCreating, k0rdent.SecurityGroupStateDeleting,
		k0rdent.SecurityGroupStateFailed, k0rdent.SecurityGroupStateUpdating,
	),
	delete: networkDeleteTable(
		failsTerminally, k0rdent.SecurityGroupStateActive, k0rdent.SecurityGroupStateCreating, k0rdent.SecurityGroupStateDeleting,
		k0rdent.SecurityGroupStateFailed, k0rdent.SecurityGroupStateUpdating,
	),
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

func rulesRequest(m securityGroupModel) securitygroup.Rules {
	return securitygroup.Rules{Ingress: ruleRequests(m.Ingress), Egress: ruleRequests(m.Egress)}
}

func ruleRequests(rules []ruleModel) []k0rdent.SecurityGroupRule {
	out := make([]k0rdent.SecurityGroupRule, len(rules))
	for i, rule := range rules {
		out[i] = ruleRequest(rule)
	}
	return out
}

func ruleRequest(rule ruleModel) k0rdent.SecurityGroupRule {
	return k0rdent.SecurityGroupRule{
		Name:                 optionalString(rule.Name),
		Action:               k0rdent.SecurityGroupRuleAction(rule.Action.ValueString()),
		Protocol:             k0rdent.SecurityGroupRuleProtocol(rule.Protocol.ValueString()),
		SourcePrefix:         rule.SourcePrefix.ValueString(),
		DestinationPrefix:    rule.DestinationPrefix.ValueString(),
		SourcePortRange:      optionalString(rule.SourcePortRange),
		DestinationPortRange: optionalString(rule.DestinationPortRange),
	}
}

func securityGroupState(g securitygroup.Group, prior securityGroupModel, defaults defaultTags) (securityGroupModel, diag.Diagnostics) {
	md, diags := prior.metadata().readTagged(g.DisplayName, g.Description, tagAnswerOfRequired(g.Tags), defaults)
	fields := securityGroupFieldsFrom(g)
	if fields.RuleCount.IsNull() && g.Rules.Ingress != nil && g.Rules.Egress != nil {
		fields.RuleCount = types.Int64Value(int64(len(g.Rules.Ingress) + len(g.Rules.Egress)))
	}

	return securityGroupModel{
		ID:                      types.StringValue(g.Id),
		CreateToken:             types.StringNull(),
		Region:                  prior.Region,
		Project:                 prior.Project,
		Timeouts:                prior.Timeouts,
		OnCreateTimeout:         prior.OnCreateTimeout,
		AdoptUID:                prior.AdoptUID,
		DisplayName:             md.DisplayName,
		Description:             md.Description,
		Tags:                    md.Tags,
		TagsAll:                 md.TagsAll,
		Ingress:                 rulesFrom(g.Rules.Ingress, prior.Ingress),
		Egress:                  rulesFrom(g.Rules.Egress, prior.Egress),
		securityGroupReadFields: fields,
	}, diags
}

func rulesFrom(rules []k0rdent.SecurityGroupRule, prior []ruleModel) []ruleModel {
	var out []ruleModel
	for i, rule := range rules {
		m := ruleFrom(rule)
		if i < len(prior) {
			m.Name = answeredString(rule.Name, prior[i].Name)
			m.SourcePrefix = keepSpelling(prior[i].SourcePrefix, m.SourcePrefix, securitygroup.NormalizePrefix)
			m.DestinationPrefix = keepSpelling(prior[i].DestinationPrefix, m.DestinationPrefix, securitygroup.NormalizePrefix)
			m.SourcePortRange = keepSpelling(prior[i].SourcePortRange, m.SourcePortRange, securitygroup.NormalizePortRange)
			m.DestinationPortRange = keepSpelling(prior[i].DestinationPortRange, m.DestinationPortRange, securitygroup.NormalizePortRange)
		}
		out = append(out, m)
	}
	return out
}

func keepSpelling(prior, got types.String, normalize func(string) string) types.String {
	spelling := prior.ValueString()
	normalized := normalize(spelling)
	if !got.IsNull() && normalized != spelling && normalized == got.ValueString() {
		return prior
	}
	return got
}

func ruleFrom(rule k0rdent.SecurityGroupRule) ruleModel {
	return ruleModel{
		Name:                 stringOrNull(rule.Name),
		Action:               types.StringValue(string(rule.Action)),
		Protocol:             types.StringValue(string(rule.Protocol)),
		SourcePrefix:         types.StringValue(rule.SourcePrefix),
		DestinationPrefix:    types.StringValue(rule.DestinationPrefix),
		SourcePortRange:      stringOrNull(rule.SourcePortRange),
		DestinationPortRange: stringOrNull(rule.DestinationPortRange),
	}
}

const (
	securityGroupApply  = "the security group to be applied"
	securityGroupChange = "the security group change to be applied"
)
