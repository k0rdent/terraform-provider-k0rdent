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
	_ datasource.DataSource              = (*organizationsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*organizationsDataSource)(nil)
)

func newOrganizationsDataSource() datasource.DataSource { return &organizationsDataSource{} }

type organizationsDataSource struct{ meta *Meta }

type organizationsModel struct {
	Status           types.String             `tfsdk:"status"`
	DisplayNameRegex types.String             `tfsdk:"display_name_regex"`
	Organizations    []organizationEntryModel `tfsdk:"organizations"`
	IDs              types.List               `tfsdk:"ids"`
}

type organizationEntryModel struct {
	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	Status      types.String `tfsdk:"status"`
	SelfLink    types.String `tfsdk:"self_link"`
}

func (d *organizationsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(organizationsDataSourceSuffix)
}

func (d *organizationsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every organization the token can see.\n\n" +
			"`" + ResourceName(projectResourceSuffix) + "` takes an organization's `id` in " +
			"`organization_id`. This is where to find it, including for an organization that " +
			"holds no project yet, which `" + ResourceName(projectsDataSourceSuffix) + "` cannot " +
			"report.",
		Attributes: map[string]schema.Attribute{
			nameStatus: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Only return organizations in this lifecycle status: " +
					enumProse(k0rdent.ListOrganizationsParamsStatusValues()) + ". Filtered by the platform.",
				Validators: []validator.String{oneOfEnum(k0rdent.ListOrganizationsParamsStatusValues())},
			},
			nameDisplayNameRegex: displayNameRegexAttribute("organizations"),
			"organizations": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The organizations. Sorted by `id`. That order is stable " +
					"across reads but not across insertions, so a new organization can shift every " +
					"index after it: address them with `for_each` rather than `organizations[0]`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "The id that goes in `" + ResourceName(projectResourceSuffix) +
								"`'s `organization_id`.",
						},
						nameDisplayName: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Human-readable name. Null for an organization created before the platform required one.",
						},
						nameDescription: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "Free-form text describing it, for people to read. Null when " +
								"the credential holds no role on the organization that reads its settings, " +
								"such as `organizations-viewer`: a project-scoped credential, or " +
								"`compute-admin` alone on the organization, gets only the id, name, status " +
								"and link. Also null for an organization created before the platform " +
								"required a description.",
						},
						nameStatus: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "Lifecycle status. `active` is the one a project can be " +
								"created in.",
						},
						nameSelfLink: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Server-defined URL for this organization.",
						},
					},
				},
			},
			"ids": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Just the ids, for `for_each` and `contains`. Same order as " +
					"`organizations`: sorted by `id`.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *organizationsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *organizationsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data organizationsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	filter, diags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, types.StringNull())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	var params k0rdent.ListOrganizationsParams
	if status, ok := known(data.Status); ok {
		value := k0rdent.ListOrganizationsParamsStatus(status)
		params.Status = &value
	}

	organizations, ok := listByOffset(&resp.Diagnostics, "organizations",
		func(o k0rdent.Organization) string { return deref(o.Id) },
		func(offset, limit int32) (page[k0rdent.Organization], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := d.meta.Client.ListOrganizationsWithResponse(ctx, &params)
			return listPageFromResponse(got, err, func(payload *k0rdent.OrganizationPage) page[k0rdent.Organization] {
				return page[k0rdent.Organization]{items: rowsOf(payload.Organizations), total: payload.TotalCount}
			})
		})
	if !ok {
		return
	}

	organizations = slices.DeleteFunc(organizations, func(o k0rdent.Organization) bool {
		return !filter.keeps(filterSubject{displayName: o.DisplayName})
	})
	data.Organizations = make([]organizationEntryModel, 0, len(organizations))
	for _, o := range organizations {
		data.Organizations = append(data.Organizations, organizationEntryModel{
			ID:          stringOrNull(o.Id),
			DisplayName: textOrNull(o.DisplayName),
			Description: textOrNull(o.Description),
			Status:      enumOrNull(o.Status),
			SelfLink:    stringOrNull(o.SelfLink),
		})
	}

	slices.SortStableFunc(data.Organizations, func(a, b organizationEntryModel) int {
		return cmp.Compare(a.ID.ValueString(), b.ID.ValueString())
	})

	data.IDs, diags = listedIDs(ctx, data.Organizations, func(row organizationEntryModel) types.String { return row.ID })
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
