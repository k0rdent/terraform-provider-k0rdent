package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

const securityGroupKind = "security group"

var (
	_ resource.Resource                   = (*securityGroupResource)(nil)
	_ resource.ResourceWithConfigure      = (*securityGroupResource)(nil)
	_ resource.ResourceWithImportState    = (*securityGroupResource)(nil)
	_ resource.ResourceWithIdentity       = (*securityGroupResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*securityGroupResource)(nil)
	_ resource.ResourceWithValidateConfig = (*securityGroupResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*securityGroupResource)(nil)
)

func newSecurityGroupResource() resource.Resource {
	r := &securityGroupResource{}
	r.kind = r.ops
	return r
}

type securityGroupResource struct {
	meta *Meta
	scopedResource[securityGroupModel, securitygroup.Group]
}

type securityGroupModel struct {
	ID          types.String   `tfsdk:"id"`
	Region      types.String   `tfsdk:"region"`
	Project     types.String   `tfsdk:"project"`
	DisplayName types.String   `tfsdk:"display_name"`
	Description types.String   `tfsdk:"description"`
	Tags        types.Map      `tfsdk:"tags"`
	TagsAll     types.Map      `tfsdk:"tags_all"`
	Ingress     []ruleModel    `tfsdk:"ingress"`
	Egress      []ruleModel    `tfsdk:"egress"`
	Timeouts    timeouts.Value `tfsdk:"timeouts"`
	securityGroupReadFields

	uid string
}

func (m securityGroupModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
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
	ingressRulesDescription = "Rules filtering traffic arriving at the instance, in evaluation order."
	egressRulesDescription  = "Rules filtering traffic leaving the instance, in evaluation order.\n\nRules are stateless by " +
		"default. On the `nico` fabric, an egress `tcp` or `udp` rule with a `destination_port_range` and no " +
		"`source_port_range` is stateful. Return traffic for that rule needs no matching ingress rule. " +
		"It is a property of the enforcement and is not reported back, so nothing in this schema can " +
		"show it."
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
			"Requires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{
				Create: true, Update: true, Delete: true,
			}),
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
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"id": generatedIDAttribute("Group name, unique in the project among live groups. Omit it to generate an ID from `tf-` and " +
				"16 hex digits. The provider can use that ID to look up a create whose reply was lost.\n\nA group " +
				"mid-teardown keeps its name: recreating one with the same `id` is refused with `409` until the " +
				"old one has finished deleting."),
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. Free text, not unique.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descFreeForm,
			},
			"tags": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels. The API accepts freeform JSON tag values. A Terraform map has one element " +
					"type. This schema uses strings because every API value can round-trip through a string.",
				Validators: []validator.Map{reservedTags},
			},
			tagsAllAttribute: tagsAllSchemaAttribute(""),
			nameRuleCount: schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "Rules in the group, ingress plus egress, as the platform counts " +
					"them. A write is refused when it would push this above 256.",
				PlanModifiers: []planmodifier.Int64{ruleCount{"Planned as the number of `ingress` and `egress` rules."}},
			},
			nameOwnerKind: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Set to `vpc` when the platform owns this group rather than the " +
					"tenant: a VPC's DEFAULT group. Such a group cannot be modified or deleted, " +
					"so a value here means this resource cannot manage what it is pointed at.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descLifecycleState,
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this group.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	describeReplacement(&resp.Schema, securityGroupKind)
}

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

func (r *securityGroupResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *securityGroupResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	modifyScopePlan(ctx, r.meta, req, resp)
	owned := string(k0rdent.SecurityGroupOwnerKindVpc)
	planTagsAllOwned(ctx, r.meta, securityGroupKind, nameOwnerKind, owned, req, resp)
	refusePlatformOwned(ctx, nameOwnerKind, owned,
		[]string{nameDisplayName, nameDescription, "tags", nameIngress, nameEgress}, req, resp)
	refuseOwnedCreate(ctx, r.meta, ownedKind{securityGroupKind, ResourceName(securityGroupResourceSuffix), nameOwnerKind},
		func(ctx context.Context, target clusterTarget, id string) (string, string, bool) {
			got, _, _, err := securityGroupReader(r.meta, target, id)(ctx)
			if err != nil || got == nil || !got.IsVPCDefault() {
				return "", "", false
			}
			return owned, scopedImportID(target)(id), true
		}, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	planResume(ctx, req, resp)
	planSettledState(ctx, securityGroupStates.settle, req, resp)
}

func (r *securityGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan securityGroupModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, securityGroupStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, ok := checkedCreateKey(plan.ID, true, securityGroupKind, &resp.Diagnostics)
	if !ok {
		return
	}

	rules := rulesRequest(plan)
	body := securitygroup.CreateRequest{Rules: &rules}
	body.Id = &key.id
	body.DisplayName, body.Description = md.DisplayName, md.Description
	body.Tags = key.taggedFreeform(freeformTags(md.Tags))
	create := convergingCreate{
		key: key, kind: securityGroupKind, what: "create the security group", claims: r.meta.claims,
		resourceName: ResourceName(securityGroupResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.networkScope().Client.CreateSecurityGroup(ctx, target.region, target.project, body)
			if securitygroup.IsScopeMismatch(err) {
				return createAnswer{rejected: err}
			}
			return createAnswerFrom(response, err, func(created *securitygroup.Group) (string, string) {
				return created.Id, uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, securityGroupReader(r.meta, target, id), func(found *securitygroup.Group) (string, string) {
				return createTokenOfFreeform(presentMap(found.Tags)), uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("securityGroupId"),
		busy: newBusyRetry("createSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", key.id),
			securityGroupReader(r.meta, target, key.id), securityGroupStates.state, string(k0rdent.SecurityGroupStateDeleting))),
	}
	createFinish[securityGroupModel]{
		operation: "createSecurityGroup", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, "the security group to be applied")
		},
		read: func(ctx context.Context, id string) (securityGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
}

func (r *securityGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.ops().Read(ctx, req, resp)
}

func (r *securityGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, "the security group to be applied")
	if !ok {
		return
	}
	defer update.cancel()
	ctx, target, id := update.ctx, update.target, update.prior.ID.ValueString()
	// An omitted `rules` keeps the platform's rules, so it's always sent.
	rules := rulesRequest(update.plan)
	if update.changed || !rules.Equal(rulesRequest(update.prior)) {
		if !r.keepGroupCreateToken(ctx, target, id, req.Private, &update.metadata, &resp.Diagnostics) {
			return
		}
		busy := newBusyRetry("updateSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", id),
			securityGroupReader(r.meta, target, id), securityGroupStates.state,
			string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)))
		var updated network.Response[securitygroup.Group]
		var err error
		body := securitygroup.UpdateRequest{Rules: &rules}
		body.DisplayName, body.Description = update.metadata.DisplayName, update.metadata.Description
		body.Tags = freeformTags(update.metadata.Tags)
		waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
			updated, err = r.meta.networkScope().Client.UpdateSecurityGroup(ctx, target.region, target.project, id, body)
			return rawWriteResult(updated, err)
		})
		httpResp, raw := updated.HTTPResult()
		if waitErr != nil {
			busy.report(&resp.Diagnostics, "update the security group", httpResp, raw, waitErr)
			return
		}
		if err != nil || updated.GetJSON200() == nil {
			addAPIError(&resp.Diagnostics, "update the security group", httpResp, raw, err)
			return
		}
		if err := r.waitForSettled(ctx, target, id, "the security group change to be applied"); err != nil {
			addWaitError(&resp.Diagnostics, "The security group did not settle after the change", err)
			return
		}
	}

	o.readBack(ctx, target, update.plan, update.prior, "the security group change to be applied",
		"The security group did not settle after the change", resp)
}

func (r *securityGroupResource) keepGroupCreateToken(ctx context.Context, target clusterTarget, id string,
	private privateState, md *metadataFields, diags *diag.Diagnostics) bool {
	if md.Tags == nil {
		return true
	}
	current := readTagUpdateTarget(ctx, securityGroupKind, id, securityGroupReader(r.meta, target, id), diags)
	if current == nil || !confirmUpdateIdentity(ctx, private, securityGroupKind, id, diags,
		func(context.Context) (string, bool, diag.Diagnostics) { return uidOf(current.Uid), true, nil }) {
		return false
	}
	md.Tags = keepCreateToken(md.Tags, createTokenOfFreeform(presentMap(current.Tags)))
	return true
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at securityGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteSecurityGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, func(t clusterTarget, at securityGroupModel) func(context.Context) (*http.Response, []byte, error) {
		id := at.ID.ValueString()
		send := func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.networkScope().Client.DeleteSecurityGroup(ctx, t.region, t.project, id))
		}
		if len(vpcBindingsOf(r.meta).leftHolding(t, id)) > 0 {
			send = releasedByLeftVPCs(r.meta, t, id, send)
		}
		return send
	})
}

func (r *securityGroupResource) ops() scopedOps[securityGroupModel, securitygroup.Group] {
	return scopedOps[securityGroupModel, securitygroup.Group]{
		meta: r.meta, states: securityGroupStates,
		ownedBy: nameOwnerKind, ownedValue: string(k0rdent.SecurityGroupOwnerKindVpc),
		reader: func(t clusterTarget, at securityGroupModel) stateRead[securitygroup.Group] {
			return securityGroupReader(r.meta, t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
		refused: func(ctx context.Context, t clusterTarget, at securityGroupModel, diags *diag.Diagnostics) {
			r.nameTheHolders(ctx, t, at.ID.ValueString(), diags)
		},
	}
}

func (m securityGroupModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *securityGroupResource) nameTheHolders(ctx context.Context, target clusterTarget, id string, diags *diag.Diagnostics) {
	got, err := r.meta.networkScope().Client.ListSecurityGroupAttachments(ctx, target.region, target.project, id)
	if err != nil {
		return
	}

	holders := make([]string, 0, len(got.Attachments))
	for _, a := range got.Attachments {
		holders = append(holders, fmt.Sprintf("%s %s (%s)", a.Kind, a.Id, a.State))
	}
	if len(holders) == 0 {
		diags.AddWarning(
			"Nothing live is holding this security group",
			"The platform refused the delete, but the attachment list is empty. Only live holders "+
				"are listed, so a VPC or cluster that is still tearing down would not appear here. "+
				"Try again once it has finished.",
		)
		return
	}

	detail := fmt.Sprintf("Detach it from these before deleting it:\n\n  %s", strings.Join(holders, "\n  "))
	if got.HasFailedHolder() {
		detail += "\n\nA `failed` holder is usually a delete the platform couldn't finish. Nothing can " +
			"detach the group from it: the platform releases the group when it finishes deleting the " +
			"holder, so report the holder to whoever runs the landscape. " +
			removedBlockAdvice(securityGroupKind, ResourceName(securityGroupResourceSuffix))
	}
	diags.AddWarning("What is holding this security group", redactDiagnosticText(detail))
}

func (r *securityGroupResource) read(ctx context.Context, target clusterTarget, id string, prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, securityGroupKind, securityGroupReader(r.meta, target, id))
	if got == nil {
		return securityGroupModel{}, false, diags
	}
	out, d := securityGroupState(*got, prior, r.meta.defaultTags())
	diags.Append(d...)
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *securityGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return securityGroupStates.awaitSettled(ctx, r.meta.Wait, what, securityGroupReader(r.meta, target, id))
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
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.SecurityGroupStateActive):   {verdict: settled},
			string(k0rdent.SecurityGroupStateCreating): {verdict: keepWaiting},
			string(k0rdent.SecurityGroupStateUpdating): {verdict: keepWaiting},
			string(k0rdent.SecurityGroupStateDeleting): {verdict: keepWaiting},
			string(k0rdent.SecurityGroupStateFailed):   {verdict: failsTerminally, detail: true},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.SecurityGroupStateDeleting): {verdict: keepWaiting},
			string(k0rdent.SecurityGroupStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.SecurityGroupStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.SecurityGroupStateCreating): {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.SecurityGroupStateUpdating): {verdict: failsTerminally, says: afterDelete},
		},
	},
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

func securityGroupStateFrom(g k0rdent.SecurityGroup, prior securityGroupModel, defaults defaultTags) (securityGroupModel, diag.Diagnostics) {
	return securityGroupState(securitygroup.FromWire(g), prior, defaults)
}

func securityGroupState(g securitygroup.Group, prior securityGroupModel, defaults defaultTags) (securityGroupModel, diag.Diagnostics) {
	tags, diags := tagAnswerOfRequired(g.Tags).forResource(prior.Tags)
	md := prior.metadata().read(metadataAnswer{DisplayName: g.DisplayName, Description: g.Description, Tags: tags, Defaults: defaults})

	return securityGroupModel{
		ID:                      types.StringValue(g.Id),
		Region:                  prior.Region,
		Project:                 prior.Project,
		Timeouts:                prior.Timeouts,
		DisplayName:             md.DisplayName,
		Description:             md.Description,
		Tags:                    md.Tags,
		TagsAll:                 md.TagsAll,
		Ingress:                 rulesFrom(g.Rules.Ingress, prior.Ingress),
		Egress:                  rulesFrom(g.Rules.Egress, prior.Egress),
		securityGroupReadFields: securityGroupFieldsFrom(g),
	}, diags
}

func rulesFrom(rules []k0rdent.SecurityGroupRule, prior []ruleModel) []ruleModel {
	var out []ruleModel
	for i, rule := range rules {
		m := ruleFrom(rule)
		if i < len(prior) {
			m.SourcePortRange = keepPortSpelling(prior[i].SourcePortRange, m.SourcePortRange)
			m.DestinationPortRange = keepPortSpelling(prior[i].DestinationPortRange, m.DestinationPortRange)
		}
		out = append(out, m)
	}
	return out
}

func keepPortSpelling(prior, got types.String) types.String {
	spelling := prior.ValueString()
	normalized := securitygroup.NormalizePortRange(spelling)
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
