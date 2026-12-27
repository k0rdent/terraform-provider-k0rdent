package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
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

const vpcPeeringKind = "VPC peering"

var (
	_ resource.Resource                 = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithConfigure    = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithImportState  = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithIdentity     = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithUpgradeState = (*vpcPeeringResource)(nil)
)

func vpcPeeringResourceWith(defaults *providerDefaults) func() resource.Resource {
	return func() resource.Resource { return &vpcPeeringResource{defaults: defaults} }
}

type vpcPeeringResource struct {
	meta *Meta

	defaults *providerDefaults
}

type vpcPeeringModel struct {
	ID          types.String   `tfsdk:"id"`
	Region      types.String   `tfsdk:"region"`
	Project     types.String   `tfsdk:"project"`
	VPC         types.String   `tfsdk:"vpc"`
	RemoteVPC   types.String   `tfsdk:"remote_vpc"`
	DisplayName types.String   `tfsdk:"display_name"`
	Description types.String   `tfsdk:"description"`
	Tags        types.Map      `tfsdk:"tags"`
	TagsAll     types.Map      `tfsdk:"tags_all"`
	LocalVPC    types.String   `tfsdk:"local_vpc"`
	State       types.String   `tfsdk:"state"`
	SelfLink    types.String   `tfsdk:"self_link"`
	Timeouts    timeouts.Value `tfsdk:"timeouts"`

	uid string
}

func (m vpcPeeringModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
}

func (r *vpcPeeringResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(vpcPeeringResourceSuffix)
}

func (r *vpcPeeringResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[vpcPeeringResourceSuffix].upgraders()
}

func (r *vpcPeeringResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceString := []planmodifier.String{stringplanmodifier.RequiresReplace()}

	resp.Schema = scopedCreateDeleteSchema(ctx, stateHistories[vpcPeeringResourceSuffix].version(),
		"One side of a peering between two VPCs in the same region.\n\n"+
			"**Creating this does not connect anything on its own.** The project that owns "+
			"`remote_vpc` has to declare its own mirrored peering pointing back, and until it "+
			"does the peering is half-open. That is a normal state, not an error, and this side's "+
			"`state` can't show it. The mirror is listed under `remote_vpc`, so after a create the "+
			"provider lists that VPC's peerings: when it finds an `active` one pointing back it says "+
			"nothing, and otherwise it warns, saying what it found. It reads only a `remote_vpc` in "+
			"this peering's own region and project. For one anywhere else, or one whose read is "+
			"refused, the warning says so and the far side has to be confirmed out of band.\n\n"+
			"**A peering outlives the VPC it points at.** If the remote VPC's owning cluster is "+
			"deleted, this object survives, still `active`, naming a VPC that is gone, carrying "+
			"no traffic. The platform will not remove it on the strength of another project's "+
			"delete. Destroying it, or destroying the owner of the local VPC, is what clears it.\n\n"+
			"If a destroy stops after the cluster or instance group that owns `vpc` or `remote_vpc` "+
			"has taken that VPC with it, a later plan that reads the owner as deleting, or failed "+
			"after a teardown, warns on each peering it would create against that VPC. If the VPC is "+
			"still gone when the apply runs, the apply fails with an error naming the VPC. Running "+
			"`terraform destroy` finishes the teardown.\n\n"+
			"Requires `region` and `project` on the provider.",
		"Peering name, unique within the project. Omit it and the "+
			"provider generates one, `tf-` and 16 hex digits, so that a create whose answer "+
			"is lost can be read back rather than sent twice.",
		map[string]schema.Attribute{
			"vpc": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the local VPC this peering is declared under. Find it " +
					"with the `" + ResourceName(vpcsDataSourceSuffix) + "` data source: a VPC is " +
					"created with a cluster or instance group, never on its own.",
				PlanModifiers: replaceString,
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameRemoteVPC: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The counterpart VPC: its id, for one in this peering's own " +
					"region and project, or its `self_link`, for one anywhere else.\n\n" +
					"Name a VPC in the same project by id, through the `vpc` attribute of the " +
					"cluster or instance group that brought it. That stays known while the owner " +
					"changes, so renaming it replaces no peering. A `self_link` read from the `" +
					ResourceName(vpcDataSourceSuffix) + "` data source does not: Terraform reads the " +
					"data source during the apply when the owner has a change pending, and a value " +
					"it doesn't know at plan replaces the peering. The provider sends an id as the " +
					"URI the API takes, built from the contract's path for a VPC. Moving between an " +
					"id, a `self_link`, and a path or absolute URL that name the same VPC replaces " +
					"nothing: the plan is an in-place update, and the apply only reads the peering " +
					"back.\n\n" +
					"It must be an `active` VPC in the same region, and not the local one. It may " +
					"be in a project you have no permission on, because declaring this side is " +
					"not by itself enough to establish the peering.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(remoteVPCRequiresReplace,
					"Replaces the peering unless the new value names the same VPC.",
					"Replaces the peering unless the new value names the same VPC.")},
				Validators: []validator.String{remoteVPCReference},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. The API has no update for a peering, so even this can't change in place.",
				PlanModifiers:       replaceString,
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descFreeForm,
				PlanModifiers:       replaceString,
			},
			"tags": schema.MapAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "User-defined labels, settable only at creation.",
				PlanModifiers:       []planmodifier.Map{replaceTagsIfTheyChange(r.defaults)},
				Validators:          []validator.Map{reservedTags},
			},
			tagsAllAttribute: tagsAllSchemaAttribute(" The API sets a peering's tags only at creation, " +
				"so a change to the provider's `" + defaultTagsAttribute + "` reaches a new peering and leaves " +
				"one that exists as it is, with a warning in the plan."),

			"local_vpc": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "URI of the local VPC, as the platform resolved it from `vpc`. " +
					"Always in this resource's own project.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameState: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle state **of this side only**. `active` means this " +
					"declaration is applied on the fabric. It says nothing about whether the " +
					"counterpart has been declared or whether traffic flows.",
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this peering.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		})
	describeReplacement(&resp.Schema, "peering")
}

func (r *vpcPeeringResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *vpcPeeringResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	modifyScopePlan(ctx, r.meta, req, resp)
	warnHeldVPCWrite(ctx, r.meta, req, resp, localVPC, remoteVPC)
	planTagsAllAtCreation(ctx, r.meta, vpcPeeringKind, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	planResume(ctx, req, resp)
	planSettledState(ctx, vpcPeeringStates.settle, req, resp)
}

func (r *vpcPeeringResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan vpcPeeringModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, vpcPeeringStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	key, ok := checkedCreateKey(plan.ID, true, vpcPeeringKind, &resp.Diagnostics)
	if !ok {
		return
	}

	vpc := plan.VPC.ValueString()
	remote := remoteVPCURI(target, plan.RemoteVPC.ValueString())
	body := k0rdent.VPCPeeringCreateRequest{
		Id:          &key.id,
		RemoteVpc:   remote,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        key.tagged(md.Tags),
	}
	create := convergingCreate{
		key: key, kind: vpcPeeringKind, what: "create the VPC peering",
		resourceName: ResourceName(vpcPeeringResourceSuffix),
		importID:     nestedScopedImportID(target, vpc),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.Client.CreateVPCPeeringWithResponse(ctx, target.region, target.project, vpc, body)
			return createAnswerFrom(response, err, func(created *k0rdent.VPCPeering) (string, string) {
				return deref(created.Id), uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, vpc, id), func(found *k0rdent.VPCPeering) (string, string) {
				return createTokenOf(found.Tags), uidOf(found.Uid)
			})
		},
		busy: newBusyRetry(operationCreateVPCPeering, r.meta.Wait, r.dependencies(target, vpc, remote)...),
		refused: func(diags *diag.Diagnostics, resp *http.Response, body []byte) bool {
			return addMissingVPCError(diags, "create the VPC peering", target, resp, body, vpc, remote)
		},
	}
	created, ok := createFinish[vpcPeeringModel]{
		operation: operationCreateVPCPeering, target: target,
		parentAttr: "vpc", parentID: vpc,
		waitSummary: "This side of the VPC peering did not become active",
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, vpc, id)
		},
		read: func(ctx context.Context, id string) (vpcPeeringModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, vpc, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
	if !ok {
		return
	}

	resp.Diagnostics.Append(r.counterpart(ctx, target, vpc, created.ID.ValueString(), remote)...)
}

func (r *vpcPeeringResource) counterpart(ctx context.Context, target clusterTarget, vpc, id, remote string) diag.Diagnostics {
	var diags diag.Diagnostics
	const halfOpen = "This peering carries traffic only once the other side is declared"
	warn := func(detail string) { diags.AddWarning(halfOpen, redactDiagnosticText(detail)) }
	unchecked := func(why string) {
		warn(fmt.Sprintf("%q is now declared on %q. Traffic flows only when the "+
			"project owning %q creates its own mirrored peering pointing back at this VPC. %s, so "+
			"confirm it out of band: a half-open peering stays `active` and reports no error.",
			id, vpc, remote, why))
	}

	p, ok := vpcRoute.params(remote)
	if !ok {
		unchecked(fmt.Sprintf("%q isn't a VPC's self_link, so its peerings couldn't be listed", remote))
		return diags
	}
	if p[nameRegion] != target.region || p[nameProject] != target.project {
		unchecked(fmt.Sprintf("That VPC is in project %q of region %q, outside the region and project "+
			"this peering is in, which is all the provider reads, so its peerings weren't listed", p[nameProject], p[nameRegion]))
		return diags
	}
	listed, err := readVPCPeerings(ctx, r.meta, target, p["id"])
	if err != nil {
		unchecked(fmt.Sprintf("Listing that VPC's peerings to check failed (%s)",
			strings.TrimSuffix(strings.TrimSpace(err.Error()), ".")))
		return diags
	}

	var pending *k0rdent.VPCPeering
	for i, peer := range listed {
		back, ok := vpcRoute.params(deref(peer.RemoteVpc))
		if !ok || back[nameRegion] != target.region || back[nameProject] != target.project || back["id"] != vpc {
			continue
		}
		if stateString(peer.State) == string(k0rdent.VPCPeeringStateActive) {
			return diags
		}
		if pending == nil {
			pending = &listed[i]
		}
	}
	if pending != nil {
		warn(fmt.Sprintf("%q is now declared on %q, and %q has its mirror, %q, which reads `%s`. "+
			"Traffic flows once both sides are `active`.",
			id, vpc, remote, deref(pending.Id), stateString(pending.State)))
		return diags
	}
	warn(fmt.Sprintf("%q is now declared on %q, and %q lists no peering pointing "+
		"back at it, so no traffic flows yet. Declare the mirrored peering on that VPC, with `remote_vpc` "+
		"naming this one: a half-open peering stays `active` and reports no error.", id, vpc, remote))
	return diags
}

func (r *vpcPeeringResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.ops().Read(ctx, req, resp)
}

func (r *vpcPeeringResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	r.ops().updateWithoutWrite(ctx, req, resp, "this side of the peering to be applied",
		"The VPC peering did not finish provisioning", "The VPC peering did not settle")
}

func (r *vpcPeeringResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at vpcPeeringModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.Client.DeleteVPCPeeringWithResponse(ctx, t.region, t.project, at.VPC.ValueString(), at.ID.ValueString()))
		}
	})
}

func (r *vpcPeeringResource) ops() scopedOps[vpcPeeringModel, k0rdent.VPCPeering] {
	return scopedOps[vpcPeeringModel, k0rdent.VPCPeering]{
		meta: r.meta, states: vpcPeeringStates,
		reader: func(t clusterTarget, at vpcPeeringModel) stateRead[k0rdent.VPCPeering] {
			return r.reader(t, at.VPC.ValueString(), at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.VPC.ValueString(), at.ID.ValueString(), prior)
		},
	}
}

func (m vpcPeeringModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *vpcPeeringResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, r.meta, importForm{
		resource: ResourceName(vpcPeeringResourceSuffix),
		key:      "id",
		parent:   "vpc",
		example:  "vpc-training/to-inference",
	}, req, resp)
}

func (r *vpcPeeringResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("id", "vpc")
}

func (r *vpcPeeringResource) read(ctx context.Context, target clusterTarget, vpc, id string, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, vpcPeeringKind, r.reader(target, vpc, id))
	if got == nil {
		return vpcPeeringModel{}, false, diags
	}
	out, d := vpcPeeringStateFrom(*got, vpc, prior, r.meta.defaultTags())
	diags.Append(d...)
	if !prior.RemoteVPC.IsNull() && !prior.RemoteVPC.IsUnknown() && !out.RemoteVPC.IsNull() &&
		sameRemoteVPC(target, prior.RemoteVPC.ValueString(), out.RemoteVPC.ValueString()) {
		out.RemoteVPC = prior.RemoteVPC
	}
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *vpcPeeringResource) dependencies(target clusterTarget, vpc, remote string) []dependency {
	deps := []dependency{vpcDependency(r.meta, target, vpc)}
	if p, ok := vpcRoute.params(remote); ok && p[nameRegion] == target.region && p[nameProject] == target.project && p["id"] != vpc {
		deps = append(deps, vpcDependency(r.meta, target, p["id"]))
	}
	return deps
}

func sameRemoteVPC(target clusterTarget, a, b string) bool {
	if a == b {
		return true
	}
	ta, ia, okA := remoteVPCTarget(target, a)
	tb, ib, okB := remoteVPCTarget(target, b)
	return okA && okB && ta == tb && ia == ib
}

func remoteVPCRequiresReplace(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() || req.PlanValue.IsNull() || req.StateValue.IsNull() {
		resp.RequiresReplace = true
		return
	}
	var region, project types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameRegion), &region)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameProject), &project)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target := clusterTarget{region: region.ValueString(), project: project.ValueString()}
	resp.RequiresReplace = !sameRemoteVPC(target, req.StateValue.ValueString(), req.PlanValue.ValueString())
}

var remoteVPCReference = stringCheck{
	described: "an id must be lower-case letters, digits and hyphens, starting with a letter and not " +
		"ending with a hyphen. A self_link is sent as written",
	check: func(raw string) (string, string) {
		if strings.Contains(raw, "/") {
			return "", ""
		}
		return urlSafeIdentifier.check(raw)
	},
}

func (r *vpcPeeringResource) waitForSettled(ctx context.Context, target clusterTarget, vpc, id string) error {
	return vpcPeeringStates.awaitSettled(ctx, r.meta.Wait, "this side of the peering to be applied", r.reader(target, vpc, id))
}

func (r *vpcPeeringResource) reader(target clusterTarget, vpc, id string) stateRead[k0rdent.VPCPeering] {
	return func(ctx context.Context) (*k0rdent.VPCPeering, *http.Response, []byte, error) {
		return readJSON200(r.meta.Client.GetVPCPeeringWithResponse(ctx, target.region, target.project, vpc, id))
	}
}

var vpcPeeringStates = stateKind[k0rdent.VPCPeering]{
	name:     vpcPeeringKind,
	resource: vpcPeeringResourceSuffix,
	subject:  "this side of the peering",
	deleting: string(k0rdent.VPCPeeringStateDeleting),
	busy:     []string{string(k0rdent.VPCPeeringStateCreating)},
	state: func(p k0rdent.VPCPeering) (string, bool) {
		return stateString(p.State), stateString(p.State) != ""
	},
	detail: func(p k0rdent.VPCPeering) string { return stateDetail(p.StateMessage, "") },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.VPCPeeringStateActive):   {verdict: settled},
			string(k0rdent.VPCPeeringStateCreating): {verdict: keepWaiting},
			string(k0rdent.VPCPeeringStateDeleting): {verdict: keepWaiting},
			string(k0rdent.VPCPeeringStateFailed):   {verdict: failsTerminally, detail: true},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.VPCPeeringStateDeleting): {verdict: keepWaiting},
			string(k0rdent.VPCPeeringStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.VPCPeeringStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.VPCPeeringStateCreating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func vpcPeeringStateFrom(p k0rdent.VPCPeering, vpc string, prior vpcPeeringModel, defaults defaultTags) (vpcPeeringModel, diag.Diagnostics) {
	tags, diags := tagAnswerOf(p.Tags).forResource(prior.Tags)
	md := prior.metadata().read(metadataAnswer{DisplayName: p.DisplayName, Description: p.Description, Tags: tags, Defaults: defaults})

	out := vpcPeeringModel{
		ID:          types.StringValue(deref(p.Id)),
		Region:      prior.Region,
		Project:     prior.Project,
		Timeouts:    prior.Timeouts,
		VPC:         types.StringValue(vpc),
		RemoteVPC:   stringOrNull(p.RemoteVpc),
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        md.Tags,
		TagsAll:     md.TagsAll,
		LocalVPC:    stringOrNull(p.LocalVpc),
		State:       types.StringNull(),
		SelfLink:    stringOrNull(p.SelfLink),
	}
	if p.State != nil {
		out.State = types.StringValue(string(*p.State))
	}

	return out, diags
}
