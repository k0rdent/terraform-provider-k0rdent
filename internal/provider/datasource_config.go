package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

type dataSourceBase struct {
	suffix string
	meta   *Meta
}

func (d *dataSourceBase) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(d.suffix)
}

func (d *dataSourceBase) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func getDataSourceConfig(ctx context.Context, config tfsdk.Config, model any, diags *diag.Diagnostics) bool {
	diags.Append(config.Get(ctx, model)...)
	return !diags.HasError()
}
