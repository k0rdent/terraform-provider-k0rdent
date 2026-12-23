package provider

import (
	"context"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = (*regionsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*regionsDataSource)(nil)
)

func newRegionsDataSource() datasource.DataSource {
	return &regionsDataSource{dataSourceBase: dataSourceBase{suffix: regionsDataSourceSuffix}}
}

type regionsDataSource struct{ dataSourceBase }

type regionsModel struct {
	IncludeGlobal types.Bool         `tfsdk:"include_global"`
	Regions       []regionEntryModel `tfsdk:"regions"`
	IDs           []string           `tfsdk:"ids"`
	ProjectIDs    []string           `tfsdk:"project_region_ids"`
}

type regionEntryModel struct {
	ID            types.String `tfsdk:"id"`
	Type          types.String `tfsdk:"type"`
	HostsProjects types.Bool   `tfsdk:"hosts_projects"`
}

func (d *regionsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every region the token can reach.\n\nOperators define region IDs. There's no published list. Use " +
			"this data source to find an ID for the provider's `region`.",
		Attributes: map[string]schema.Attribute{
			"include_global": optionalDataSourceBool("Include the `global` control-plane tier even where it holds no " +
				"compute. Left out, `global` is listed only where it hosts projects, which is the " +
				"all-in-one install that runs compute under it."),
			"regions": computedObjectList("The regions. Sorted by `id`.\n\nThe order stays the same when the platform reorders the "+
				"response. Adding a region shifts the indexes of any regions that sort after it. Prefer "+
				"`for_each` over `[0]`.",
				map[string]schema.Attribute{
					"id":   computedString("The value that goes in the provider's `region`."),
					"type": computedString("`regional` or `global`."),
					"hosts_projects": computedBool("Whether a project can be created here: the regions a `" +
						ResourceName(projectResourceSuffix) + "`'s `region` accepts. Every `regional` " +
						"region does. `global` does only on an installation that runs compute under it."),
				}),
			"ids": computedStringList("Just the ids, for `for_each` and `contains`. Sorted by `id` " +
				"alongside `regions`, so `ids[i]` is the id of `regions[i]`."),
			"project_region_ids": computedStringList("The ids of the regions that host projects, sorted: the values a `" +
				ResourceName(projectResourceSuffix) + "`'s `region` takes. The contract asks a client " +
				"offering a choice of project region to offer these, not the `regional` ones."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *regionsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data regionsModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}

	page, err := d.meta.readRegions(ctx)
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "list the regions", err)
		return
	}

	regions := page.Regions
	sort.SliceStable(regions, func(i, j int) bool { return regions[i].Id < regions[j].Id })

	data.Regions = []regionEntryModel{}
	for _, r := range regions {
		if r.Id == globalRegion && !data.IncludeGlobal.ValueBool() && !r.HostsProjects {
			continue
		}
		data.Regions = append(data.Regions, regionEntryModel{
			ID:            types.StringValue(r.Id),
			Type:          types.StringValue(string(r.Type)),
			HostsProjects: types.BoolValue(r.HostsProjects),
		})
	}

	data.IDs = listedIDs(data.Regions, func(r regionEntryModel) types.String { return r.ID })
	data.ProjectIDs = page.ProjectRegionIDs()

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
