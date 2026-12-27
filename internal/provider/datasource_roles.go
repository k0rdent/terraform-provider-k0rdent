package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/iam"
)

var (
	_ datasource.DataSource              = (*rolesDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*rolesDataSource)(nil)
)

const rolesDataSourceSuffix = nameRoles

func newRolesDataSource() datasource.DataSource { return &rolesDataSource{} }

type rolesDataSource struct{ meta *Meta }

type rolesModel struct {
	OrganizationID   types.String     `tfsdk:"organization_id"`
	Scope            types.String     `tfsdk:"scope"`
	DisplayNameRegex types.String     `tfsdk:"display_name_regex"`
	Roles            []roleEntryModel `tfsdk:"roles"`
	IDs              types.List       `tfsdk:"ids"`
}

type roleEntryModel struct {
	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	Scopes      types.List   `tfsdk:"scopes"`
	Permissions types.List   `tfsdk:"permissions"`
}

func (d *rolesDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(rolesDataSourceSuffix)
}

func (d *rolesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The roles an organization defines.\n\n" +
			"A service account's `roles`, as `" + ResourceName(serviceAccountsDataSourceSuffix) + "` reports " +
			"them, are role `id`s such as `compute-admin`. This is where to read what each one is. A role " +
			"can be bound only at the tiers its `scopes` list.",
		Attributes: map[string]schema.Attribute{
			nameOrganizationID: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The organization whose roles to list.",
				Validators:          idValidators(),
			},
			nameScope: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Only return roles that can be bound at this tier: " +
					enumProse(k0rdent.RoleScopesValues()) + ". Filtered by the provider, after the whole list is read.",
				Validators: []validator.String{oneOfEnum(k0rdent.RoleScopesValues())},
			},
			nameDisplayNameRegex: displayNameRegexAttribute(nameRoles),
			nameRoles: schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The roles, sorted by `id`. Address them with `for_each` rather " +
					"than an index: a new role shifts every index after it.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "The id a service account's `roles` list.",
						},
						nameDisplayName: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Human-readable name the role is shown under.",
						},
						nameDescription: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "What the role is for, if the platform says.",
						},
						nameScopes: schema.ListAttribute{
							Computed:            true,
							ElementType:         types.StringType,
							MarkdownDescription: "The tiers the role can be bound at: `platform`, `org`, `project`.",
						},
						"permissions": schema.ListAttribute{
							Computed:            true,
							ElementType:         types.StringType,
							MarkdownDescription: "The permissions the role grants, in the platform's order.",
						},
					},
				},
			},
			"ids": schema.ListAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Just the ids, for `contains` and `for_each`. Same order as `roles`.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *rolesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *rolesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data rolesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}
	org := data.OrganizationID.ValueString()
	filter, filterDiags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, types.StringNull())
	resp.Diagnostics.Append(filterDiags...)
	if resp.Diagnostics.HasError() {
		return
	}
	scope := d.meta.iamScope()
	read := iam.RoleCatalogReader(func(ctx context.Context, params *k0rdent.ListRolesParams) (k0rdent.RolePage, error) {
		return scope.Client.ListRoles(ctx, org, params)
	})
	selection := iam.RoleSelection{DisplayName: filter.displayName}
	if !data.Scope.IsNull() {
		selection.Scope = new(k0rdent.RoleScopes(data.Scope.ValueString()))
	}
	p := cappedPager(OffsetPageLimit)
	roles, stable, err := read.Select(ctx, selection, p.size, p.maxPages, 1+offsetRereads)
	roles, ok := reportOffsetCatalog(&resp.Diagnostics, nameRoles, roles, stable, err)
	if !ok {
		return
	}
	data.Roles = make([]roleEntryModel, 0, len(roles))
	for _, r := range roles {
		scopeList, diags := types.ListValueFrom(ctx, types.StringType, enumStrings(r.Scopes...))
		resp.Diagnostics.Append(diags...)
		perms, diags := types.ListValueFrom(ctx, types.StringType, r.Permissions)
		resp.Diagnostics.Append(diags...)
		data.Roles = append(data.Roles, roleEntryModel{
			ID:          types.StringValue(r.Id),
			DisplayName: types.StringValue(r.DisplayName),
			Description: stringOrNull(r.Description),
			Scopes:      scopeList,
			Permissions: perms,
		})
	}
	list, diags := listedIDs(ctx, data.Roles, func(row roleEntryModel) types.String { return row.ID })
	resp.Diagnostics.Append(diags...)
	data.IDs = list
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
