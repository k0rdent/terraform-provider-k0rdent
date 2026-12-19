package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = (*serviceAccountDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*serviceAccountDataSource)(nil)
)

func newServiceAccountDataSource() datasource.DataSource {
	return &serviceAccountDataSource{dataSourceBase: dataSourceBase{suffix: serviceAccountDataSourceSuffix}}
}

type serviceAccountDataSource struct{ dataSourceBase }

type serviceAccountDataSourceModel struct {
	serviceAccountView

	OrganizationID types.String `tfsdk:"organization_id"`
}

func (d *serviceAccountDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := serviceAccountViewAttributes()
	attrs["id"] = requiredBoundedDataSourceID("Service account id.")
	attrs[nameOrganizationID] = requiredBoundedDataSourceID("The organization the service account is in.")
	attrs[nameStatus] = computedString("`active`, or `disabled`, in which case no credential of it mints a " +
		"token and its outstanding tokens were revoked when it was disabled.")
	attrs["active_credential_count"] = computedInt64("Credentials that haven't expired, of the five an account can hold. " +
		"It drops on its own as credentials lapse.")
	resp.Schema = schema.Schema{
		MarkdownDescription: "One service account, read rather than managed.\n\nUse this data source to supply a pipeline's " +
			"`client_id` or check that the account is still `active`. The account's destroy stays outside " +
			"this state file. Like the resource, it takes no `region` and no `project`, and is addressed " +
			"inside an organization. Unlike a project's, the organization can't be looked up from the id: " +
			"the platform lists service accounts only within a scope.",
		Attributes: attrs,
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *serviceAccountDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data serviceAccountDataSourceModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	sa, err := d.meta.iamScope().Client.GetServiceAccount(ctx, data.OrganizationID.ValueString(), data.ID.ValueString())
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "read the service account", err)
		return
	}
	view, diags := serviceAccountViewFrom(ctx, sa)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	view.ID = data.ID
	data.serviceAccountView = view

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
