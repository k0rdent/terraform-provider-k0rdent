package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ resource.Resource                 = (*projectResource)(nil)
	_ resource.ResourceWithConfigure    = (*projectResource)(nil)
	_ resource.ResourceWithImportState  = (*projectResource)(nil)
	_ resource.ResourceWithIdentity     = (*projectResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*projectResource)(nil)
	_ resource.ResourceWithUpgradeState = (*projectResource)(nil)
)

func newProjectResource() resource.Resource {
	return &projectResource{}
}

type projectResource struct{ meta *Meta }

type projectModel struct {
	ID             types.String   `tfsdk:"id"`
	OrganizationID types.String   `tfsdk:"organization_id"`
	Region         types.String   `tfsdk:"region"`
	DisplayName    types.String   `tfsdk:"display_name"`
	Description    types.String   `tfsdk:"description"`
	Status         types.String   `tfsdk:"status"`
	SelfLink       types.String   `tfsdk:"self_link"`
	Timeouts       timeouts.Value `tfsdk:"timeouts"`
	AllowReplace   types.Bool     `tfsdk:"allow_replace"`

	uid string
}

func (m projectModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

func (r *projectResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(projectResourceSuffix)
}

func (r *projectResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[projectResourceSuffix].upgraders()
}

func (r *projectResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[projectResourceSuffix].version(),
		MarkdownDescription: "A project, which is the scope most other resources in this provider are created inside.\n\nA " +
			"project takes no `project` argument. Its `region` isn't part of its address. The project lives " +
			"on the global control-plane tier and is addressed within its organization. It's created in one region and " +
			"locked to it, and every regional resource in it has to be in that region. The value it " +
			"produces in `id` is what goes in the provider block's `project`, or in another resource's " +
			"`project` argument.\n\nThe provider block cannot take a value that is unknown at plan time. If " +
			"this configuration creates the provider block's target project, set `id` so the value is " +
			"known. A resource's own `project` argument can use a value that becomes known later.\n\nDeleting " +
			"a project doesn't delete what it holds. The platform refuses while it holds clusters, and " +
			"keeps its networks, subnets, VPCs, security groups, file stores and the like under the " +
			"project's id. A new project with the same id restores access to those objects. They continue " +
			"to count against the organization's quota after deletion. Destroy fails while the project still " +
			"holds objects that block deletion. It names each one. Set the provider's `" +
			deleteNonemptyAttribute +
			"` to `true` to delete it anyway. Destroy then names any remaining objects it finds and " +
			"warns when it cannot list the project's holdings. A " +
			"create names what a new project already holds. Delete those objects themselves to remove them. " +
			"Platform-owned objects don't block destroy. A VPC, its default security group and a cluster's " +
			"own network go with their cluster or instance group. If the owner is gone, the provider waits " +
			"up to 3 minutes for platform cleanup. It warns if the object remains because the tenant API " +
			"can't delete it.\n\n**This provider cannot create an organization.** That is an operator-plane " +
			"operation and is not reachable by a tenant credential, so `organization_id` is an input. The `" +
			ResourceName(projectsDataSourceSuffix) +
			"` data source reports it per project.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{Delete: true}),
		},
		Attributes: map[string]schema.Attribute{
			"id": generatedIDAttribute("Project id, the value the provider block's `project` takes. Unique inside its organization. " +
				"Omit it to generate an ID from `tf-` and 16 hex digits. The ID is known after apply. The " +
				"provider uses it to look up a create whose reply was lost."),
			nameOrganizationID: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The organization to create the project in. A project cannot be " +
					"moved between organizations, so changing this replaces it. The platform refuses " +
					"to delete a project that still holds clusters, so a replacement fails until they " +
					"are gone. It does not remove what else the project holds, and it does " +
					"not disable project-scoped API keys: revoke those yourself. The `" +
					ResourceName(organizationsDataSourceSuffix) + "` data source lists the " +
					"organizations the credential can see." +
					knownGap("An API key may list no organizations, and `"+
						ResourceName(projectsDataSourceSuffix)+"` can only report an organization that "+
						"already holds a project. So the first project in an organization takes "+
						"its id as a literal."),
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "The region the project is created in and locked to. Every regional " +
					"resource in the project has to be in this region. Defaults to the provider's `region`, " +
					"and a project needs one or the other. The region has to be one that can hold a project: " +
					"the `" + ResourceName(regionsDataSourceSuffix) + "` data source lists each region's " +
					"`hosts_projects`. A project's region is fixed at create. Changing it directly or through the " +
					"provider's default region replaces the project. A project made before regions were " +
					"required reads back with none and can't be given one: leave `region` out for it.",
				Validators: regionIDValidators(),
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. Mutable. Removing it clears it.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Free-form description. Mutable. Removing it clears it.",
			},
			nameStatus: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle status as last read. `active` is usable. `suspended` and " +
					"`disabled` are steady states the platform can hold a project in, and are " +
					"reported rather than waited out or treated as a failure.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this project.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	declareReplacementGuard(&resp.Schema, projectTenantState)
}

func (r *projectResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, projectTenantState, req, resp)
	r.planRegion(ctx, req, resp)
}

func (r *projectResource) planRegion(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	at := path.Root(nameRegion)
	var config, state types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, at, &config)...)
	creating := req.State.Raw.IsNull()
	if !creating {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &state)...)
	}
	if resp.Diagnostics.HasError() || config.IsUnknown() {
		return
	}
	if !creating && state.IsNull() && config.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, types.StringNull())...)
		return
	}
	if !creating && state.IsNull() {
		// The platform refuses a region on an update.
		resp.Diagnostics.AddAttributeError(at, "This project has no region to set",
			fmt.Sprintf("The platform reports no region for this project: it was made before projects "+
				"were locked to a region, and its region can't be set afterwards. So remove `region` from "+
				"this resource, and the project keeps working as it is. A project in %q is a new "+
				"project, with a new id. If this plan ran with -refresh=false, state may not have "+
				"read the project's region yet: plan again with a refresh first.", config.ValueString()))
		return
	}

	deflt := ""
	if r.meta != nil {
		deflt = r.meta.Region
	}
	out := resolveScopeValue(config, state, deflt, false, creating)
	switch {
	case !out.Write && creating:
		resp.Diagnostics.AddAttributeError(at, "A project needs a region",
			redactDiagnosticText("A project is created in one region and locked to it, and neither this "+
				"resource's `region` nor the provider's `region` is set. Set one of them. "+whereProjectsGo(ctx, r.meta)))
		return
	case !out.Write:
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, state)...)
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, out.Value)...)
	if out.Replace {
		resp.RequiresReplace = append(resp.RequiresReplace, at)
	}
	if creating || out.Replace {
		checkProjectRegion(ctx, r.meta, out.Value.ValueString(), &resp.Diagnostics)
	}
}

func (r *projectResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *projectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan projectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	key, ok := checkedCreateKey(plan.ID, false, nameProject, &resp.Diagnostics)
	if !ok {
		return
	}
	org := plan.OrganizationID.ValueString()
	body := k0rdent.ProjectCreateRequest{
		Id:          &key.id,
		Region:      plan.Region.ValueString(),
		DisplayName: optionalString(plan.DisplayName),
		Description: optionalString(plan.Description),
	}

	var got *k0rdent.Project
	outcome, made, diags := convergingCreate{
		key: key, kind: nameProject, what: "create the project",
		resourceName: ResourceName(projectResourceSuffix),
		importID:     func(id string) string { return org + "/" + id },
		send: func(ctx context.Context) createAnswer {
			receipt, err := r.meta.projectScope().Client.CreateProjectInOrg(ctx, org, body)
			if receipt.IdentityMismatch {
				return createAnswer{rejected: err}
			}
			response, raw, err := sdkHTTPResult(receipt.Answer, err)
			if err == nil && statusOf(response) == http.StatusCreated {
				got = &receipt.Project
			}
			return createAnswer{id: deref(receipt.Project.Id), uid: uidOf(receipt.Project.Uid), resp: response, body: raw, err: err}
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(org, id), func(found *k0rdent.Project) (string, string) {
				got = found
				return "", uidOf(found.Uid)
			})
		},
	}.run(ctx)
	resp.Diagnostics.Append(diags...)
	switch {
	case outcome == createFailed:
		return
	case outcome == createUnconfirmed || got == nil:
		resp.Diagnostics.Append(recordUnconfirmed(ctx, req.Plan, &resp.State, made.id)...)
		if outcome == createDone {
			resp.Diagnostics.AddError("The new project could not be read",
				fmt.Sprintf("`createProjectInOrg` answered %q without a project body.", made.id))
		}
		return
	}

	out := projectStateFrom(*got, plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, out.uid)...)
	warnProjectInherits(ctx, r.meta, out.Region.ValueString(), out.ID.ValueString(), org, &resp.Diagnostics)
}

func (r *projectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	got, diags := readObject(ctx, nameProject, r.reader(state.OrganizationID.ValueString(), state.ID.ValueString()))
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if got == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	out := projectStateFrom(*got, state)
	if !refreshedOwnObject(ctx, req.Private, resp, nameProject, state.ID.ValueString(), out.uid) {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}

func (r *projectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	var plan, state projectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if !confirmUpdateIdentity(ctx, req.Private, nameProject, id, &resp.Diagnostics,
		func(ctx context.Context) (string, bool, diag.Diagnostics) {
			got, readDiags := readObject(ctx, nameProject, r.reader(state.OrganizationID.ValueString(), id))
			if got == nil {
				return "", false, readDiags
			}
			return uidOf(got.Uid), true, readDiags
		}) {
		return
	}

	md, changed, diags := plan.metadata().patch(ctx, state.metadata())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Timeouts = plan.Timeouts
	if changed {
		got, httpResp, body, err := projectResult(r.meta.projectScope().Client.UpdateProjectInOrg(ctx, state.OrganizationID.ValueString(),
			state.ID.ValueString(), k0rdent.ProjectUpdateRequest{DisplayName: md.DisplayName, Description: md.Description}))
		if got == nil {
			addAPIError(&resp.Diagnostics, "update the project", httpResp, body, err)
			return
		}
		state = projectStateFrom(*got, plan)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *projectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := withTimeout(ctx, state.Timeouts.Delete, projectStates.timeout(r.meta.Wait), &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	org, id := state.OrganizationID.ValueString(), state.ID.ValueString()
	region := state.Region.ValueString()
	path, err := deleteRequestPath(k0rdent.NewDeleteProjectInOrgRequest(deleteRequestOrigin(r.meta.Endpoint), org, id))
	if err != nil {
		addAPIError(&resp.Diagnostics, "delete the project", nil, nil, err)
		return
	}
	identity := deleteIdentity{id: id, uid: heldUID(ctx, req.Private)}
	owned := projectStates.deleteTarget(identity, r.reader(org, id))
	projectStates.destroy(ctx, r.meta.Wait, path, func(ctx context.Context) (*http.Response, []byte, error) {
		if err := checkOwnProjectDelete(ctx, r.meta, region, owned, &resp.Diagnostics); err != nil {
			return nil, nil, err
		}
		return sdkHTTPResult(r.meta.projectScope().Client.DeleteProjectInOrg(ctx, org, id))
	}, owned.read, identity, &resp.Diagnostics)
}

func checkOwnProjectDelete(ctx context.Context, meta *Meta, region string, owned deleteTarget[k0rdent.Project], diags *diag.Diagnostics) error {
	var checked diag.Diagnostics
	refused := checkProjectDelete(ctx, meta, region, owned.identity.id, &checked)
	moved := owned.verify(ctx)
	var another anotherObject
	if errors.Is(moved, errDeleteTargetGone) || errors.As(moved, &another) {
		return moved
	}
	diags.Append(checked...)
	if refused != nil {
		return refused
	}
	return moved
}

func (r *projectResource) reader(org, id string) stateRead[k0rdent.Project] {
	return func(ctx context.Context) (*k0rdent.Project, *http.Response, []byte, error) {
		return r.meta.readProject(ctx, org, id)
	}
}

func (r *projectResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	id, knownID := knownPlanString(ctx, plan, "id")
	org, knownOrg := knownPlanString(ctx, plan, nameOrganizationID)
	if !knownID || !knownOrg || r.meta == nil || r.meta.Client == nil {
		return
	}
	got, _, _, err := r.reader(org, id)(ctx)
	if err != nil || got == nil || stateString(got.Status) == projectStates.deleting {
		return
	}
	existing{kind: nameProject, resourceName: ResourceName(projectResourceSuffix), id: id}.warnImport(diags, org+"/"+id)
}

var projectStates = stateKind[k0rdent.Project]{
	name:     nameProject,
	resource: projectResourceSuffix,
	uid:      func(p k0rdent.Project) string { return uidOf(p.Uid) },
	deleting: string(k0rdent.ProjectStatusDeleting),
	state: func(p k0rdent.Project) (string, bool) {
		return stateString(p.Status), stateString(p.Status) != ""
	},
	delete: stateTable{
		states: map[string]stateRule{
			string(k0rdent.ProjectStatusDeleting):  {verdict: keepWaiting},
			string(k0rdent.ProjectStatusActive):    {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ProjectStatusSuspended): {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ProjectStatusDisabled):  {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func (r *projectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	raw := req.ID
	if raw == "" && req.Identity != nil && !req.Identity.Raw.IsNull() {
		raw = projectIdentityImportID(ctx, req.Identity, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	org, id, ok := splitProjectImportID(raw)
	if !ok {
		resp.Diagnostics.AddError(
			"The import id is not in the expected form",
			fmt.Sprintf("Importing a %s needs `organization/project` or a project id, and %q is "+
				"neither. Both halves are lower-case letters, digits and hyphens.",
				ResourceName(projectResourceSuffix), raw))
		return
	}
	if org == "" {
		if org, ok = findProjectOrganization(ctx, r.meta, id, &resp.Diagnostics); !ok {
			return
		}
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameOrganizationID), org)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

func projectIdentityImportID(ctx context.Context, identity *tfsdk.ResourceIdentity, diags *diag.Diagnostics) string {
	var org, id types.String
	diags.Append(identity.GetAttribute(ctx, path.Root(nameOrganizationID), &org)...)
	diags.Append(identity.GetAttribute(ctx, path.Root("id"), &id)...)
	for name, v := range map[string]string{nameOrganizationID: org.ValueString(), "id": id.ValueString()} {
		if strings.Contains(v, "/") {
			diags.AddAttributeError(path.Root(name), "The import identity is not in the expected form",
				fmt.Sprintf("`%s` is %q, and it's a single id, with no slash: lower-case letters, digits "+
					"and hyphens.", name, v))
		}
	}
	if diags.HasError() {
		return ""
	}
	if org.ValueString() == "" {
		return id.ValueString()
	}
	return org.ValueString() + "/" + id.ValueString()
}

func (r *projectResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{Attributes: map[string]identityschema.Attribute{
		nameOrganizationID: identityschema.StringAttribute{
			OptionalForImport: true,
			Description: "Id of the organization that holds the project. Left out on import, it is " +
				"looked up, and an id more than one organization holds is refused.",
		},
		"id": identityschema.StringAttribute{
			RequiredForImport: true,
			Description:       "The project's id.",
		},
	}}
}

func splitProjectImportID(raw string) (org, id string, ok bool) {
	parts, counted, _ := splitImportID(raw, 1, 2)
	if !counted || slices.ContainsFunc(parts, func(part string) bool { return !pathSegment.MatchString(part) }) {
		return "", "", false
	}
	if len(parts) == 2 {
		return parts[0], parts[1], true
	}
	return "", parts[0], true
}

func findProjectOrganization(ctx context.Context, meta *Meta, id string, diags *diag.Diagnostics) (string, bool) {
	p, ok := findProject(ctx, meta, id, diags)
	if !ok {
		return "", false
	}
	return stateString(p.OrganizationId), true
}

func findProject(ctx context.Context, meta *Meta, id string, diags *diag.Diagnostics) (k0rdent.Project, bool) {
	search := id
	params := k0rdent.ListProjectsParams{Search: &search}
	rows, err := readProjects(ctx, meta, params)
	var (
		unended   errListDidNotEnd
		unsettled errListDidNotSettle
	)
	switch {
	case errors.As(err, &unended):
		diags.AddError("The list of projects did not end", projectOrganizationAdvice(unended.Error(), id))
		return k0rdent.Project{}, false
	case errors.As(err, &unsettled):
		diags.AddError("The list of projects could not be verified", projectOrganizationAdvice(unsettled.Error(), id))
		return k0rdent.Project{}, false
	case err != nil:
		addListError(diags, "projects", err)
		return k0rdent.Project{}, false
	}
	var orgs []string
	var found k0rdent.Project
	for _, p := range rows {
		if o := stateString(p.OrganizationId); stateString(p.Id) == id && o != "" && !slices.Contains(orgs, o) {
			orgs = append(orgs, o)
			found = p
		}
	}
	slices.Sort(orgs)
	switch len(orgs) {
	case 1:
		return found, true
	case 0:
	default:
		diags.AddError(
			"More than one organization has this project id",
			redactDiagnosticText(fmt.Sprintf("Project %q exists in %s. Name the organization: `organization/project` "+
				"when importing, or `organization_id` when reading it with the data source.",
				id, strings.Join(orgs, ", "))))
		return k0rdent.Project{}, false
	}
	diags.AddError(
		"No such project",
		fmt.Sprintf("No project with id %q is visible to this credential. Check the id, or name "+
			"the organization as well if the credential cannot list projects.", id))
	return k0rdent.Project{}, false
}

func projectOrganizationAdvice(err, id string) string {
	return fmt.Sprintf("%s So there's no telling whether another organization also holds %q. Name "+
		"the organization: `organization/project` when importing, or `organization_id` when "+
		"reading it with the data source.", err, id)
}

func projectStateFrom(p k0rdent.Project, prior projectModel) projectModel {
	entry := projectEntryFrom(p, prior.metadata())
	if entry.OrganizationID.IsNull() {
		entry.OrganizationID = prior.OrganizationID
	}
	if entry.Region.ValueString() == "" {
		entry.Region = prior.Region
	}
	return projectModel{
		ID:             entry.ID,
		OrganizationID: entry.OrganizationID,
		Region:         entry.Region,
		DisplayName:    entry.DisplayName,
		Description:    entry.Description,
		Status:         entry.Status,
		SelfLink:       entry.SelfLink,
		Timeouts:       prior.Timeouts,
		uid:            uidOf(p.Uid),
	}
}
