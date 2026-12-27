package provider

import (
	"cmp"
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ datasource.DataSource              = (*projectsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*projectsDataSource)(nil)
)

func newProjectsDataSource() datasource.DataSource { return &projectsDataSource{} }

type projectsDataSource struct{ meta *Meta }

type projectsModel struct {
	OrganizationID   types.String        `tfsdk:"organization_id"`
	DisplayNameRegex types.String        `tfsdk:"display_name_regex"`
	Status           types.String        `tfsdk:"status"`
	Projects         []projectEntryModel `tfsdk:"projects"`
	IDs              types.List          `tfsdk:"ids"`
}

type projectEntryModel struct {
	ID             types.String `tfsdk:"id"`
	DisplayName    types.String `tfsdk:"display_name"`
	Description    types.String `tfsdk:"description"`
	Status         types.String `tfsdk:"status"`
	OrganizationID types.String `tfsdk:"organization_id"`
	Region         types.String `tfsdk:"region"`
	SelfLink       types.String `tfsdk:"self_link"`
}

func projectEntryFrom(p k0rdent.Project, prior tenantMetadata) projectEntryModel {
	return projectEntryModel{
		ID:             stringOrNull(p.Id),
		DisplayName:    answeredString(p.DisplayName, prior.DisplayName),
		Description:    answeredString(p.Description, prior.Description),
		Status:         enumOrNull(p.Status),
		OrganizationID: stringOrNull(p.OrganizationId),
		Region:         stringOrNull(p.Region),
		SelfLink:       stringOrNull(p.SelfLink),
	}
}

func (d *projectsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(projectsDataSourceSuffix)
}

func (d *projectsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every project the token can reach.\n\n" +
			"The provider's `project` takes a project's `id`. This is where to find it.",
		Attributes: map[string]schema.Attribute{
			nameOrganizationID: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Only return projects in this organization.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameDisplayNameRegex: displayNameRegexAttribute("projects"),
			nameStatus:           stateFilterAttribute("projects", nameStatus, projectStatusesFilter, true),
			"projects": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The projects. Sorted by `id`, then `organization_id`. The order is stable across reads. " +
					"Inserting a project shifts the indexes after it. Use `for_each` for stable keys. An index such " +
					"as `projects[0]` can refer to a different entry later.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "The id that goes in the provider's `project`.",
						},
						nameDisplayName: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Human-readable name. Null when the project has none.",
						},
						nameDescription: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Free-form text describing it, for people to read. Null when the project has none.",
						},
						nameStatus: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "`active`, `suspended`, `disabled` or `deleting`.",
						},
						nameOrganizationID: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "The organization this project belongs to.",
						},
						nameRegion: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "The region the project is locked to, which every regional " +
								"resource in it has to use. Null for a project made before regions were required.",
						},
						nameSelfLink: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Server-defined URL for this project.",
						},
					},
				},
			},
			"ids": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Just the slugs, for `for_each` and `contains`. Same order as " +
					"`projects`: sorted by `id`, then `organization_id`.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *projectsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *projectsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data projectsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	var params k0rdent.ListProjectsParams
	if org, ok := known(data.OrganizationID); ok {
		params.OrganizationId = &org
	}
	filter, diags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, data.Status)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if filter.state != "" {
		status := k0rdent.ListProjectsParamsStatus(filter.state)
		params.Status = &status
	}

	projects, ok := listProjects(ctx, d.meta, params, &resp.Diagnostics)
	if !ok {
		return
	}
	projects = slices.DeleteFunc(projects, func(p k0rdent.Project) bool {
		return !filter.keeps(filterSubject{displayName: p.DisplayName, state: stateString(p.Status)})
	})
	data.Projects = make([]projectEntryModel, 0, len(projects))
	for _, p := range projects {
		data.Projects = append(data.Projects, projectEntryFrom(p, tenantMetadata{}))
	}

	slices.SortStableFunc(data.Projects, func(a, b projectEntryModel) int {
		return cmp.Or(cmp.Compare(a.ID.ValueString(), b.ID.ValueString()),
			cmp.Compare(a.OrganizationID.ValueString(), b.OrganizationID.ValueString()))
	})

	data.IDs, diags = listedIDs(ctx, data.Projects, func(row projectEntryModel) types.String { return row.ID })
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
