package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = (*organizationDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*organizationDataSource)(nil)
)

const organizationDataSourceSuffix = "organization"

func newOrganizationDataSource() datasource.DataSource {
	return &organizationDataSource{dataSourceBase: dataSourceBase{suffix: organizationDataSourceSuffix}}
}

type organizationDataSource struct{ dataSourceBase }

type organizationDataSourceModel struct {
	organizationEntryModel

	CreatedAt types.String `tfsdk:"created_at"`
}

func (d *organizationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One organization, read by id.\n\nBefore creating a `" +
			ResourceName(projectResourceSuffix) +
			"`, use this data source to verify that its `organization_id` exists. Check that it reports " +
			"`active`. `" +
			ResourceName(organizationsDataSourceSuffix) +
			"` is where to find the id.\n\nLike `" +
			ResourceName(projectDataSourceSuffix) +
			"` it takes no `region` and no `project`: an organization lives on the global control-plane " +
			"tier.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The organization's id.",
				Validators:          idValidators(),
			},
			nameDisplayName: computedString("Human-friendly name. Null for an organization created before the platform required one."),
			nameDescription: computedString("Free-form text describing it, for people to read. Null for an " +
				"organization created before the platform required a description."),
			nameStatus: computedString("Lifecycle status. `active` is usable. The platform can hold an organization in `suspended` or " +
				"`disabled`. Creation reports `provisioning` or `failed`. `deleting` means the platform " +
				"accepted a teardown."),
			nameCreatedAt: computedString("When the organization was created, as RFC 3339."),
			nameSelfLink:  computedString("Platform-defined reference to this organization."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *organizationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data organizationDataSourceModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	id := data.ID.ValueString()
	o, err := d.meta.organizationScope().Client.GetOrganization(ctx, id)
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "read the organization", err)
		return
	}

	data.organizationEntryModel = organizationEntryFrom(&id, o.DisplayName, o.Description, o.SelfLink, o.Status)
	data.CreatedAt = timeOrNull(o.CreatedAt)

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
