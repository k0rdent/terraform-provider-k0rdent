package provider

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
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

func newSecurityGroupResource() resource.Resource { return &securityGroupResource{} }

type securityGroupResource struct {
	meta *Meta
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
	RuleCount   types.Int64    `tfsdk:"rule_count"`
	OwnerKind   types.String   `tfsdk:"owner_kind"`
	State       types.String   `tfsdk:"state"`
	SelfLink    types.String   `tfsdk:"self_link"`
	Timeouts    timeouts.Value `tfsdk:"timeouts"`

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

func (r *securityGroupResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(securityGroupResourceSuffix)
}

func (r *securityGroupResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[securityGroupResourceSuffix].upgraders()
}

const (
	ingressRulesDescription = "Rules filtering traffic arriving at the instance, in evaluation order."
	egressRulesDescription  = "Rules filtering traffic leaving the instance, in evaluation " +
		"order.\n\nRules are stateless, with one exception the platform applies on the " +
		"`nico` fabric: an egress `tcp` or `udp` rule with a `destination_port_range` " +
		"and no `source_port_range` is made stateful, so return traffic does not need " +
		"a matching ingress rule. It is a property of the enforcement and is not " +
		"reported back, so nothing in this schema can show it."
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
			MarkdownDescription: "Source range in CIDR notation, with host bits zero. Both prefixes " +
				"are required: a rule that constrains one side is written with `0.0.0.0/0` or " +
				"`::/0` on the other, so the intent is in the rule rather than in an omission.",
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
			"id": generatedIDAttribute("Group name, unique in the project among live groups. Omit it " +
				"and the provider generates one, `tf-` and 16 hex digits, so that a create whose " +
				"answer is lost can be read back rather than sent twice.\n\n" +
				"A group mid-teardown keeps its name: recreating one with the same `id` is " +
				"refused with `409` until the old one has finished deleting."),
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
				MarkdownDescription: "User-defined labels. The contract types tag values as freeform " +
					"JSON; this schema accepts strings, because a Terraform map has one element " +
					"type and a string is the only one every value round-trips through.",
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
	if protocol == "" || protocol == "tcp" || protocol == "udp" {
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
			got, err := r.meta.Client.GetSecurityGroupWithResponse(ctx, target.region, target.project, id)
			if err != nil || got.JSON200 == nil || got.JSON200.OwnerKind == nil || string(*got.JSON200.OwnerKind) != owned {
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
	body := k0rdent.SecurityGroupCreateRequest{
		Id:          &key.id,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        key.taggedFreeform(freeformTags(md.Tags)),
		Rules:       &rules,
	}
	create := convergingCreate{
		key: key, kind: securityGroupKind, what: "create the security group",
		resourceName: ResourceName(securityGroupResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.Client.CreateSecurityGroupWithResponse(ctx, target.region, target.project, body)
			return createAnswerFrom(response, err, func(created *k0rdent.SecurityGroup) (string, string) {
				return created.Id, uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, id), func(found *k0rdent.SecurityGroup) (string, string) {
				return createTokenOfFreeform(presentMap(found.Tags)), uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("securityGroupId"),
		busy: newBusyRetry("createSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", key.id),
			r.reader(target, key.id), securityGroupStates.state, string(k0rdent.SecurityGroupStateDeleting))),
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
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	id := state.ID.ValueString()
	md, metadataChanged := update.metadata, update.changed

	// An omitted `rules` keeps the platform's rules, so it's always sent.
	rules := rulesRequest(plan)
	if metadataChanged || !reflect.DeepEqual(rules, rulesRequest(state)) {
		if !r.sendUpdate(ctx, target, id, md, rules, &resp.Diagnostics) {
			return
		}
	}

	o.readBack(ctx, target, plan, state, "the security group change to be applied",
		"The security group did not settle after the change", resp)
}

func (r *securityGroupResource) sendUpdate(ctx context.Context, target clusterTarget, id string, md metadataFields,
	rules k0rdent.SecurityGroupRules, diags *diag.Diagnostics) bool {
	busy := newBusyRetry("updateSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", id),
		r.reader(target, id), securityGroupStates.state,
		string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)))
	var updated *k0rdent.UpdateSecurityGroupResponse
	var err error
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		updated, err = r.meta.Client.UpdateSecurityGroupWithResponse(ctx, target.region, target.project, id,
			k0rdent.SecurityGroupUpdateRequest{
				DisplayName: md.DisplayName,
				Description: md.Description,
				Tags:        freeformTags(md.Tags),
				Rules:       &rules,
			})
		return rawWriteResult(updated, err)
	})
	if waitErr != nil {
		busy.report(diags, "update the security group", updated.HTTPResponse, updated.Body, waitErr)
		return false
	}
	if err != nil || updated.JSON200 == nil {
		httpResp, respBody := updated.HTTPResult()
		addAPIError(diags, "update the security group", httpResp, respBody, err)
		return false
	}

	if err := r.waitForSettled(ctx, target, id, "the security group change to be applied"); err != nil {
		addWaitError(diags, "The security group did not settle after the change", err)
		return false
	}
	return true
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at securityGroupModel) func(context.Context) (*http.Response, []byte, error) {
		id := at.ID.ValueString()
		send := func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.Client.DeleteSecurityGroupWithResponse(ctx, t.region, t.project, id))
		}
		if len(vpcBindingsOf(r.meta).leftHolding(t, id)) > 0 {
			send = releasedByLeftVPCs(r.meta, t, id, send)
		}
		return send
	})
}

func (r *securityGroupResource) ops() scopedOps[securityGroupModel, k0rdent.SecurityGroup] {
	return scopedOps[securityGroupModel, k0rdent.SecurityGroup]{
		meta: r.meta, states: securityGroupStates,
		ownedBy: nameOwnerKind, ownedValue: string(k0rdent.SecurityGroupOwnerKindVpc),
		reader: func(t clusterTarget, at securityGroupModel) stateRead[k0rdent.SecurityGroup] {
			return r.reader(t, at.ID.ValueString())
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
	got, err := r.meta.Client.ListSecurityGroupAttachmentsWithResponse(ctx, target.region, target.project, id)
	if err != nil || got.JSON200 == nil {
		return
	}

	holders := make([]string, 0, len(got.JSON200.Attachments))
	heldByFailed := false
	for _, a := range got.JSON200.Attachments {
		holders = append(holders, fmt.Sprintf("%s %s (%s)", a.Kind, a.Id, a.State))
		heldByFailed = heldByFailed || a.State == string(k0rdent.ClusterStateFailed)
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
	if heldByFailed {
		detail += "\n\nA `failed` holder is usually a delete the platform couldn't finish. Nothing can " +
			"detach the group from it: the platform releases the group when it finishes deleting the " +
			"holder, so report the holder to whoever runs the landscape. " +
			removedBlockAdvice(securityGroupKind, ResourceName(securityGroupResourceSuffix))
	}
	diags.AddWarning("What is holding this security group", redactDiagnosticText(detail))
}

func (r *securityGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, r.meta, importForm{
		resource: ResourceName(securityGroupResourceSuffix),
		key:      "id",
	}, req, resp)
}

func (r *securityGroupResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("id", "")
}

func (r *securityGroupResource) read(ctx context.Context, target clusterTarget, id string, prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, securityGroupKind, r.reader(target, id))
	if got == nil {
		return securityGroupModel{}, false, diags
	}
	out, d := securityGroupStateFrom(*got, prior, r.meta.defaultTags())
	diags.Append(d...)
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *securityGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return securityGroupStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *securityGroupResource) reader(target clusterTarget, id string) stateRead[k0rdent.SecurityGroup] {
	return func(ctx context.Context) (*k0rdent.SecurityGroup, *http.Response, []byte, error) {
		return readJSON200(r.meta.Client.GetSecurityGroupWithResponse(ctx, target.region, target.project, id))
	}
}

var securityGroupStates = stateKind[k0rdent.SecurityGroup]{
	name:     securityGroupKind,
	resource: securityGroupResourceSuffix,
	// The contract answers 204 here, but a 409 is read too.
	deleting: string(k0rdent.SecurityGroupStateDeleting),
	busy:     []string{string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)},
	state: func(g k0rdent.SecurityGroup) (string, bool) {
		return stateString(g.State), stateString(g.State) != ""
	},
	detail: func(g k0rdent.SecurityGroup) string { return stateDetail(g.StatusReason, "") },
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

func rulesRequest(m securityGroupModel) k0rdent.SecurityGroupRules {
	out := k0rdent.SecurityGroupRules{
		Ingress: make([]k0rdent.SecurityGroupRule, 0, len(m.Ingress)),
		Egress:  make([]k0rdent.SecurityGroupRule, 0, len(m.Egress)),
	}
	for _, rule := range m.Ingress {
		out.Ingress = append(out.Ingress, ruleRequest(rule))
	}
	for _, rule := range m.Egress {
		out.Egress = append(out.Egress, ruleRequest(rule))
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
	tags, diags := tagAnswerOfRequired(g.Tags).forResource(prior.Tags)
	md := prior.metadata().read(metadataAnswer{DisplayName: g.DisplayName, Description: g.Description, Tags: tags, Defaults: defaults})

	out := securityGroupModel{
		ID:          types.StringValue(g.Id),
		Region:      prior.Region,
		Project:     prior.Project,
		Timeouts:    prior.Timeouts,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
		TagsAll:     md.TagsAll,
		RuleCount:   int64OrNull(g.RuleCount),
		OwnerKind:   types.StringNull(),
		State:       types.StringNull(),
		SelfLink:    stringOrNull(g.SelfLink),
	}
	if g.OwnerKind != nil {
		out.OwnerKind = types.StringValue(string(*g.OwnerKind))
	}
	if g.State != nil {
		out.State = types.StringValue(string(*g.State))
	}

	out.Ingress = rulesFrom(g.Rules.Ingress, prior.Ingress)
	out.Egress = rulesFrom(g.Rules.Egress, prior.Egress)

	return out, diags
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
	if prior.IsNull() || prior.IsUnknown() || got.IsNull() {
		return got
	}
	if lo, hi, ok := strings.Cut(prior.ValueString(), "-"); ok && lo == hi && lo == got.ValueString() {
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
