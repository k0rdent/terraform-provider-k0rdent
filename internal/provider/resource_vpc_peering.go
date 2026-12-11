package provider

import (
	"context"
	"errors"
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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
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
	return func() resource.Resource {
		r := &vpcPeeringResource{defaults: defaults}
		r.kind = r.ops
		return r
	}
}

type vpcPeeringResource struct {
	meta *Meta
	scopedResource[vpcPeeringModel, k0rdent.VPCPeering]

	defaults *providerDefaults
}

type vpcPeeringModel struct {
	peeringReadFields

	ID          types.String   `tfsdk:"id"`
	Region      types.String   `tfsdk:"region"`
	Project     types.String   `tfsdk:"project"`
	VPC         types.String   `tfsdk:"vpc"`
	LocalVPC    types.String   `tfsdk:"local_vpc"`
	DisplayName types.String   `tfsdk:"display_name"`
	Description types.String   `tfsdk:"description"`
	Tags        types.Map      `tfsdk:"tags"`
	TagsAll     types.Map      `tfsdk:"tags_all"`
	Timeouts    timeouts.Value `tfsdk:"timeouts"`

	uid string
}

type peeringReadFields struct {
	RemoteVPC types.String `tfsdk:"remote_vpc"`
	State     types.String `tfsdk:"state"`
	SelfLink  types.String `tfsdk:"self_link"`
}

func peeringFieldsFrom(row k0rdent.VPCPeering) peeringReadFields {
	return peeringReadFields{
		RemoteVPC: stringOrNull(row.RemoteVpc),
		State:     enumOrNull(row.State),
		SelfLink:  stringOrNull(row.SelfLink),
	}
}

func (m vpcPeeringModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
}

func (r *vpcPeeringResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceString := []planmodifier.String{stringplanmodifier.RequiresReplace()}

	resp.Schema = scopedCreateDeleteSchema(ctx, stateHistories[vpcPeeringResourceSuffix].version(),
		"One side of a peering between two VPCs in the same region.\n\n**Creating this does not connect "+
			"anything on its own.** The project that owns `remote_vpc` has to declare its own mirrored "+
			"peering pointing back, and until it does the peering is half-open. That is a normal state, not "+
			"an error, and this side's `state` can't show it. After create, the provider lists the peerings "+
			"on `remote_vpc`. It warns if it can't find an `active` peering pointing back. It reads only a "+
			"`remote_vpc` in this peering's own region and project. For one anywhere else, or one whose "+
			"read is refused, the warning says so and the far side has to be confirmed out of band.\n\n**A "+
			"peering outlives the VPC it points at.** If the remote VPC's owning cluster is deleted, this "+
			"object survives, still `active`, naming a VPC that is gone, carrying no traffic. The platform "+
			"will not remove it on the strength of another project's delete. Destroying it, or destroying "+
			"the owner of the local VPC, is what clears it.\n\nA cluster or instance group can take `vpc` or "+
			"`remote_vpc` with it during destroy. If the plan sees the owner deleting or failed after "+
			"teardown, it warns for each peering it would create on that VPC. If the VPC is still gone when "+
			"the apply runs, the apply fails with an error naming the VPC. Running `terraform destroy` "+
			"finishes the teardown.\n\nRequires `region` and `project` on the provider.",
		"Peering name, unique within the project. Omit it to generate an ID from `tf-` and 16 hex "+
			"digits. The provider can use that ID to look up a create whose reply was lost.",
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
				MarkdownDescription: "The counterpart VPC: its id, for one in this peering's own region and project, or its " +
					"`self_link`, for one anywhere else.\n\nName a VPC in the same project by id, through the `vpc` " +
					"attribute of the cluster or instance group that brought it. That stays known while the owner " +
					"changes, so renaming it replaces no peering. A `self_link` read from the `" +
					ResourceName(vpcDataSourceSuffix) +
					"` data source does not: If the VPC owner has a pending change, Terraform reads the data source " +
					"at apply. An unknown VPC ID at plan time forces replacement of the peering. The provider sends " +
					"an id as the URI the API takes, built from the contract's path for a VPC. An ID, `self_link`, " +
					"path or absolute URL can identify the same VPC. Switching between them plans an update in " +
					"place. Apply only reads the peering back.\n\nIt must be an `active` VPC in the same region, and " +
					"not the local one. It may be in a project you have no permission on, because declaring this " +
					"side is not by itself enough to establish the peering.",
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
			tagsAllAttribute: tagsAllSchemaAttribute(" The API sets VPC peering tags only at creation. A change to `" +
				defaultTagsAttribute +
				"` reaches new peerings. The plan warns that existing peerings keep their tags."),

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
	var remoteWarning error
	create := convergingCreate{
		key: key, kind: vpcPeeringKind, what: "create the VPC peering", claims: r.meta.claims,
		resourceName: ResourceName(vpcPeeringResourceSuffix),
		importID:     nestedScopedImportID(target, vpc),
		send: func(ctx context.Context) createAnswer {
			receipt, err := r.meta.peeringScope().Client.CreateVPCPeering(ctx, target.region, target.project, vpc, body)
			remoteWarning = receipt.RemoteWarning
			if conflict, mismatch := errors.AsType[*peering.CreateIdentityError](err); mismatch {
				return createAnswer{rejected: conflict}
			}
			response, raw, err := sdkHTTPResult(receipt.Answer, err)
			return createAnswer{id: receipt.ID, uid: uidOf(receipt.UID), resp: response, body: raw, err: err}
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, vpcPeeringReader(r.meta, target, vpc, id), func(found *k0rdent.VPCPeering) (string, string) {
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

	r.counterpart(ctx, &resp.Diagnostics, target, vpc, created.ID.ValueString(), remote, remoteWarning)
}

func (r *vpcPeeringResource) counterpart(ctx context.Context, diags *diag.Diagnostics, target clusterTarget, vpc, id, remote string, remoteWarning error) {
	const halfOpen = "This peering carries traffic only once the other side is declared"
	warn := func(detail string) { diags.AddWarning(halfOpen, redactDiagnosticText(detail)) }
	unchecked := func(why string) {
		if remoteWarning != nil {
			why += ". The create receipt reported " + remoteWarning.Error()
		}
		warn(fmt.Sprintf("%q is now declared on %q. Traffic flows only when the "+
			"project owning %q creates its own mirrored peering pointing back at this VPC. %s, so "+
			"confirm it out of band: a half-open peering stays `active` and reports no error.",
			id, vpc, remote, why))
	}

	peerVPC, ok := vpcref.ParseReference(remote)
	if !ok {
		unchecked(fmt.Sprintf("%q isn't a VPC's self_link, so its peerings couldn't be listed", remote))
		return
	}
	if !peerVPC.InScope(target.region, target.project) {
		unchecked(fmt.Sprintf("That VPC is in project %q of region %q, outside the region and project "+
			"this peering is in, which is all the provider reads, so its peerings weren't listed", peerVPC.Project, peerVPC.Region))
		return
	}
	if remoteWarning != nil {
		unchecked("The mirror remains unverified")
		return
	}
	listed, err := readVPCPeerings(ctx, r.meta, target, peerVPC.ID)
	if err != nil {
		unchecked(fmt.Sprintf("Listing that VPC's peerings to check failed (%s)",
			strings.TrimSuffix(strings.TrimSpace(err.Error()), ".")))
		return
	}

	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	mirror, found := peering.FindMirror(listed, local.MatchesLink)
	if mirror.Active() {
		return
	}
	if found {
		warn(fmt.Sprintf("%q is now declared on %q, and %q has its mirror, %q, which reads `%s`. "+
			"Traffic flows once both sides are `active`.",
			id, vpc, remote, mirror.ID, mirror.State))
		return
	}
	warn(fmt.Sprintf("%q is now declared on %q, and %q lists no peering pointing "+
		"back at it, so no traffic flows yet. Declare the mirrored peering on that VPC, with `remote_vpc` "+
		"naming this one: a half-open peering stays `active` and reports no error.", id, vpc, remote))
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
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at vpcPeeringModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteVPCPeeringRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.VPC.ValueString(), at.ID.ValueString()))
	}, func(t clusterTarget, at vpcPeeringModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return sdkHTTPResult(r.meta.peeringScope().Client.DeleteVPCPeering(ctx, t.region, t.project, at.VPC.ValueString(), at.ID.ValueString()))
		}
	})
}

func (r *vpcPeeringResource) ops() scopedOps[vpcPeeringModel, k0rdent.VPCPeering] {
	return scopedOps[vpcPeeringModel, k0rdent.VPCPeering]{
		meta: r.meta, states: vpcPeeringStates, parent: "vpc", example: "vpc-training/to-inference",
		reader: func(t clusterTarget, at vpcPeeringModel) stateRead[k0rdent.VPCPeering] {
			return vpcPeeringReader(r.meta, t, at.VPC.ValueString(), at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.VPC.ValueString(), at.ID.ValueString(), prior)
		},
	}
}

func (m vpcPeeringModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *vpcPeeringResource) read(ctx context.Context, target clusterTarget, vpc, id string, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, vpcPeeringKind, vpcPeeringReader(r.meta, target, vpc, id))
	if got == nil {
		return vpcPeeringModel{}, false, diags
	}
	out, d := vpcPeeringStateFrom(*got, vpc, prior, r.meta.defaultTags())
	diags.Append(d...)
	if !prior.RemoteVPC.IsNull() && !prior.RemoteVPC.IsUnknown() && !out.RemoteVPC.IsNull() &&
		sameRemoteVPC(target, prior.RemoteVPC.ValueString(), out.RemoteVPC.ValueString()) {
		out.RemoteVPC = prior.RemoteVPC
	}
	return out, true, diags
}

func (r *vpcPeeringResource) dependencies(target clusterTarget, vpc, remote string) []dependency {
	deps := []dependency{vpcDependency(r.meta, target, vpc)}
	if peerVPC, ok := vpcref.ParseReference(remote); ok && peerVPC.InScope(target.region, target.project) && peerVPC.ID != vpc {
		deps = append(deps, vpcDependency(r.meta, target, peerVPC.ID))
	}
	return deps
}

func sameRemoteVPC(target clusterTarget, a, b string) bool {
	return vpcref.SameReference(target.region, target.project, a, b)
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
	return vpcPeeringStates.awaitSettled(ctx, r.meta.Wait, "this side of the peering to be applied", vpcPeeringReader(r.meta, target, vpc, id))
}

func vpcPeeringReader(meta *Meta, target clusterTarget, vpc, id string) stateRead[k0rdent.VPCPeering] {
	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	return func(ctx context.Context) (*k0rdent.VPCPeering, *http.Response, []byte, error) {
		row, answer, err := meta.peeringScope().Client.GetVPCPeering(ctx, local, id)
		response, body, err := sdkHTTPResult(answer, err)
		return row, response, body, err
	}
}

var vpcPeeringStates = stateKind[k0rdent.VPCPeering]{
	name:     vpcPeeringKind,
	resource: vpcPeeringResourceSuffix,
	uid:      func(p k0rdent.VPCPeering) string { return uidOf(p.Uid) },
	subject:  "this side of the peering",
	deleting: string(k0rdent.VPCPeeringStateDeleting),
	busy:     []string{string(k0rdent.VPCPeeringStateCreating)},
	state: func(p k0rdent.VPCPeering) (string, bool) {
		value := stateString(p.State)
		return value, value != ""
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
		ID:                types.StringValue(deref(p.Id)),
		Region:            prior.Region,
		Project:           prior.Project,
		Timeouts:          prior.Timeouts,
		VPC:               types.StringValue(vpc),
		LocalVPC:          stringOrNull(p.LocalVpc),
		peeringReadFields: peeringFieldsFrom(p),
		DisplayName:       md.DisplayName,
		Description:       md.Description,
		Tags:              md.Tags,
		TagsAll:           md.TagsAll,
		uid:               uidOf(p.Uid),
	}

	return out, diags
}
