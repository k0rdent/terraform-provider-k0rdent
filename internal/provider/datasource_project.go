package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ datasource.DataSource              = (*projectDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*projectDataSource)(nil)
)

func newProjectDataSource() datasource.DataSource { return &projectDataSource{} }

type projectDataSource struct{ meta *Meta }

type projectDataSourceModel struct {
	ID             types.String `tfsdk:"id"`
	OrganizationID types.String `tfsdk:"organization_id"`
	Region         types.String `tfsdk:"region"`

	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	Status      types.String `tfsdk:"status"`
	CreatedAt   types.String `tfsdk:"created_at"`
	SelfLink    types.String `tfsdk:"self_link"`
}

func (d *projectDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(projectDataSourceSuffix)
}

func (d *projectDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One project, read rather than managed.\n\n" +
			"Use it to name a project another configuration owns, from the state boundary that " +
			"holds the clusters and networks inside it. `status` is what to read on that side: " +
			"a project at `deleting` still answers reads and still holds its name, and a cluster " +
			"created in one is refused.\n\n" +
			"Unlike every other data source here it takes no `region` and no `project`. A project " +
			"lives on the global control-plane tier and is addressed inside an organization. A " +
			"project's `id` is normally held by one organization, so `organization_id` can be left " +
			"out and is then looked up. If more than one organization holds the id, the read is " +
			"refused and `organization_id` has to be set.\n\n" +
			"A credential scoped to a project can read that project, with or without " +
			"`organization_id`. The platform refuses such a credential a project's read by id, " +
			"because it checks that read against the organization, so the provider reads the " +
			"project from the project list instead, which shows the credential its own projects.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Project id. This is the value the provider block's `project` takes.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameOrganizationID: schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "The organization the project is in. Looked up from `id` when " +
					"left out, in the one list request that reads the project.",
				Validators: []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The region the project is locked to. Every regional resource in " +
					"the project has to be in it, so it's the value their `region`, or the provider's, " +
					"takes. Null for a project made before regions were required.",
			},
			nameDisplayName: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Human-friendly name. Null when the project has none.",
			},
			nameDescription: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Free-form text describing it, for people to read. Null when the project has none.",
			},
			nameStatus: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle status. `active` is usable. `suspended` and `disabled` " +
					"are steady states the platform can hold a project in. `deleting` means a " +
					"teardown has been accepted and the project takes no new work, so a " +
					"configuration that is about to build inside it should check for it rather " +
					"than discover it as a 409 part way through an apply.",
			},
			nameCreatedAt: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "When the project was created, as RFC 3339. The resource does not " +
					"carry this and does not need to: it is read every run here and compared " +
					"against nothing.",
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this project.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *projectDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *projectDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data projectDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	var p k0rdent.Project
	if data.OrganizationID.IsNull() {
		row, found := findProject(ctx, d.meta, data.ID.ValueString(), &resp.Diagnostics)
		if !found {
			return
		}
		p = row
		data.OrganizationID = types.StringValue(stateString(row.OrganizationId))
	} else {
		row, ok := d.readInOrg(ctx, data.OrganizationID.ValueString(), data.ID.ValueString(), &resp.Diagnostics)
		if !ok {
			return
		}
		p = row
	}

	data.DisplayName = textOrNull(p.DisplayName)
	data.Description = textOrNull(p.Description)
	data.SelfLink = stringOrNull(p.SelfLink)

	if p.OrganizationId != nil {
		data.OrganizationID = types.StringValue(*p.OrganizationId)
	}

	data.Status = types.StringNull()
	if p.Status != nil {
		data.Status = types.StringValue(string(*p.Status))
	}
	data.Region = stringOrNull(p.Region)

	data.CreatedAt = types.StringNull()
	if p.CreatedAt != nil {
		data.CreatedAt = types.StringValue(p.CreatedAt.Format(time.RFC3339))
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *projectDataSource) readInOrg(ctx context.Context, org, id string, diags *diag.Diagnostics) (k0rdent.Project, bool) {
	got, err := d.meta.Client.GetProjectInOrgWithResponse(ctx, org, id)
	if err == nil && got.JSON200 != nil {
		return *got.JSON200, true
	}
	httpResp, body := got.HTTPResult()
	if err == nil && httpResp != nil && httpResp.StatusCode == http.StatusForbidden {
		row, found, listErr := listedProject(ctx, d.meta, org, id)
		if found {
			return row, true
		}
		advice := fmt.Sprintf("The project list doesn't show %q in organization %q either, so this "+
			"credential can't see it there. Check both ids, or read it with a credential that has "+
			"organizations-viewer or compute-viewer on the organization.", id, org)
		if listErr != nil {
			advice = fmt.Sprintf("The project list, which shows a credential scoped to a project its own "+
				"projects, couldn't be read either: %s", withoutInlineRequestID(listErr))
		}
		addAdvisedError(diags, "Could not read the project", advice, k0rdent.CheckResponse(httpResp, body))
		return k0rdent.Project{}, false
	}
	addAPIError(diags, "read the project", httpResp, body, err)
	return k0rdent.Project{}, false
}

func listedProject(ctx context.Context, meta *Meta, org, id string) (p k0rdent.Project, found bool, err error) {
	search := id
	rows, err := readProjects(ctx, meta, k0rdent.ListProjectsParams{OrganizationId: &org, Search: &search})
	if err != nil {
		return k0rdent.Project{}, false, err
	}
	for _, row := range rows {
		if stateString(row.Id) == id && stateString(row.OrganizationId) == org {
			return row, true, nil
		}
	}
	return k0rdent.Project{}, false, nil
}
