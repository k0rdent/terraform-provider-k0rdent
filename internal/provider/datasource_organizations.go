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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/organization"
)

var (
	_ datasource.DataSource              = (*organizationsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*organizationsDataSource)(nil)
)

func newOrganizationsDataSource() datasource.DataSource { return &organizationsDataSource{} }

type organizationsDataSource struct{ meta *Meta }

type organizationScope struct{ Client organization.Catalog }

func (m *Meta) organizationScope() organizationScope {
	return organizationScope{Client: organization.Catalog{Wire: m.Client.ClientInterface}}
}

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

func organizationEntryFrom[S ~string](id, name, description, link *string, status *S) organizationEntryModel {
	return organizationEntryModel{
		ID:          stringOrNull(id),
		DisplayName: textOrNull(name),
		Description: textOrNull(description),
		Status:      enumOrNull(status),
		SelfLink:    stringOrNull(link),
	}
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
				MarkdownDescription: "The organizations. Sorted by `id`. The order is stable across reads. Inserting an organization " +
					"shifts the indexes after it. Use `for_each` for stable keys. An index such as " +
					"`organizations[0]` can refer to a different entry later.",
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
							MarkdownDescription: "Free-form text describing it, for people to read. The value is null when the credential lacks " +
								"a role that reads organization settings, such as `organizations-viewer`. Project credentials " +
								"or `compute-admin` alone can read only ID, name, status and link. Also null for an " +
								"organization created before the platform required a description.",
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
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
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

	scope := d.meta.organizationScope()
	organizations, ok := listByOffsetAt(&resp.Diagnostics, projectCatalogPager(), "organizations",
		func(o k0rdent.Organization) string { return deref(o.Id) },
		func(offset, limit int32) (page[k0rdent.Organization], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := scope.Client.ListOrganizations(ctx, &params)
			return page[k0rdent.Organization]{items: rowsOf(got.Organizations), total: got.TotalCount}, err
		})
	if !ok {
		return
	}

	organizations = slices.DeleteFunc(organizations, func(o k0rdent.Organization) bool {
		return !filter.keeps(filterSubject{displayName: o.DisplayName})
	})
	data.Organizations = make([]organizationEntryModel, 0, len(organizations))
	for _, o := range organizations {
		entry := organizationEntryFrom(o.Id, o.DisplayName, o.Description, o.SelfLink, o.Status)
		data.Organizations = append(data.Organizations, entry)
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
