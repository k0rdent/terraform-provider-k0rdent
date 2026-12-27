package provider

import (
	"context"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

var (
	_ datasource.DataSource              = (*networksDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*networksDataSource)(nil)
	_ datasource.DataSource              = (*subnetsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*subnetsDataSource)(nil)
)

const (
	networksDataSourceSuffix = "networks"
	subnetsDataSourceSuffix  = "subnets"
)

func newNetworksDataSource() datasource.DataSource {
	return &networksDataSource{dataSourceBase: dataSourceBase{suffix: networksDataSourceSuffix}}
}
func newSubnetsDataSource() datasource.DataSource {
	return &subnetsDataSource{dataSourceBase: dataSourceBase{suffix: subnetsDataSourceSuffix}}
}

type networksDataSource struct{ dataSourceBase }
type subnetsDataSource struct{ dataSourceBase }

type networkSummaryModel struct {
	ID          types.String `tfsdk:"id"`
	Type        types.String `tfsdk:"type"`
	DisplayName types.String `tfsdk:"display_name"`
	Tags        types.Map    `tfsdk:"tags"`
	State       types.String `tfsdk:"state"`
	VPC         types.String `tfsdk:"vpc"`
	ClusterID   types.String `tfsdk:"cluster_id"`
	SelfLink    types.String `tfsdk:"self_link"`
}

func networkSummary(n network.Network) networkSummaryModel {
	return networkSummaryModel{
		ID:          types.StringValue(n.ID),
		Type:        types.StringValue(n.Type),
		DisplayName: stringOrNull(n.DisplayName),
		State:       textOrNull(&n.State),
		VPC:         stringOrNull(n.VPC),
		ClusterID:   stringOrNull(n.ClusterID),
		SelfLink:    stringOrNull(n.SelfLink),
	}
}

type networksModel struct {
	Region           types.String          `tfsdk:"region"`
	Project          types.String          `tfsdk:"project"`
	OnlyTenantOwned  types.Bool            `tfsdk:"only_tenant_owned"`
	Tags             types.Map             `tfsdk:"tags"`
	DisplayNameRegex types.String          `tfsdk:"display_name_regex"`
	State            types.String          `tfsdk:"state"`
	Networks         []networkSummaryModel `tfsdk:"networks"`
	IDs              []string              `tfsdk:"ids"`
}

type subnetSummaryModel struct {
	ID           types.String `tfsdk:"id"`
	DisplayName  types.String `tfsdk:"display_name"`
	Tags         types.Map    `tfsdk:"tags"`
	CIDR         types.String `tfsdk:"cidr"`
	Gateway      types.String `tfsdk:"gateway"`
	PrefixLength types.Int64  `tfsdk:"prefix_length"`
	AddressPool  types.String `tfsdk:"address_pool"`
	State        types.String `tfsdk:"state"`
	ClusterID    types.String `tfsdk:"cluster_id"`
	SelfLink     types.String `tfsdk:"self_link"`
}

func subnetSummary(s network.Subnet) subnetSummaryModel {
	return subnetSummaryModel{
		ID:           types.StringValue(deref(s.Id)),
		DisplayName:  stringOrNull(s.DisplayName),
		CIDR:         stringOrNull(s.Cidr),
		Gateway:      stringOrNull(s.Gateway),
		PrefixLength: types.Int64Value(s.PrefixLength),
		AddressPool:  stringOrNull(s.AddressPool),
		State:        enumOrNull(s.State),
		ClusterID:    stringOrNull(s.ClusterId),
		SelfLink:     stringOrNull(s.SelfLink),
	}
}

type subnetsModel struct {
	Region           types.String         `tfsdk:"region"`
	Project          types.String         `tfsdk:"project"`
	Network          types.String         `tfsdk:"network"`
	Tags             types.Map            `tfsdk:"tags"`
	DisplayNameRegex types.String         `tfsdk:"display_name_regex"`
	State            types.String         `tfsdk:"state"`
	Subnets          []subnetSummaryModel `tfsdk:"subnets"`
	CIDRs            types.List           `tfsdk:"cidrs"`
}

func (d *networksDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every network in a project, including the ones a cluster created " +
			"for itself.\n\n" +
			"A cluster-provisioned network carries a `cluster_id` and cannot be written through " +
			"the tenant API. This is the only way a configuration can see one.",
		Attributes: map[string]schema.Attribute{
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"only_tenant_owned": optionalDataSourceBool("Return only the networks with no `cluster_id`, which are the " +
				"ones a `" + ResourceName(networkResourceSuffix) + "` can manage. Filtered in " +
				"the provider: the list operation takes no filter."),
			"tags":               tagsFilterAttribute("networks"),
			nameDisplayNameRegex: displayNameRegexAttribute("networks"),
			nameState:            stateFilterAttribute("networks", nameState, networkStatesFilter, false),
			"networks": computedObjectList("The networks, sorted by `id`, which is the network's name. "+
				"That order is stable when the platform reorders them but not when one is added, "+
				"so reach an element with `for_each` rather than `networks[0]`.",
				map[string]schema.Attribute{
					"id":            computedString("The network's name."),
					"type":          computedString("`evpn`, `infiniband` or `nvlink`."),
					nameDisplayName: readDisplayNameAttribute(),
					"tags":          listedTagsAttribute(),
					nameState:       readStateAttribute(),
					"vpc":           computedString("The fabric VPC this network attaches to, on a cluster-provisioned network."),
					nameClusterID: computedString("UID of the cluster that provisioned it. Null on a " +
						"network a tenant created, set on one the cluster lifecycle owns."),
					nameSelfLink: readSelfLinkAttribute(),
				}),
			"ids": computedStringList("Just the ids, for `for_each` and `contains`. Sorted by `id`, at the same positions as `networks`."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *networksDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data networksModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	networks, ok := listNetworks(ctx, d.meta, target, &resp.Diagnostics)
	if !ok {
		return
	}

	filter, diags := readObjectFilter(ctx, data.Tags, data.DisplayNameRegex, data.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	networks, err := network.SelectCatalogByID(networks, data.OnlyTenantOwned.ValueBool())
	if err != nil {
		resp.Diagnostics.AddError("A network in this project could not be read", redactDiagnosticText(networkCatalogError(err).Error()))
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.Networks = []networkSummaryModel{}
	for _, view := range networks {
		tags := tagAnswerOf(view.Tags)
		if !filter.keeps(filterSubject{tags: tags.tags, displayName: view.DisplayName, state: view.State}) {
			continue
		}
		entry := networkSummary(view.Network)
		entry.Tags = tags.forList()
		data.Networks = append(data.Networks, entry)
	}

	data.IDs = listedIDs(data.Networks, func(n networkSummaryModel) types.String { return n.ID })

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *subnetsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every subnet inside one network, including the ones a cluster created.\n\nRead this data source " +
			"for the CIDR the platform gave a cluster. Use that CIDR in a firewall rule or peering.",
		Attributes: map[string]schema.Attribute{
			nameRegion:           dataSourceRegionAttribute(),
			nameProject:          dataSourceProjectAttribute(),
			nameNetwork:          requiredDataSourceID("Id of the network to read."),
			"tags":               tagsFilterAttribute("subnets"),
			nameDisplayNameRegex: displayNameRegexAttribute("subnets"),
			nameState:            stateFilterAttribute("subnets", nameState, subnetStatesFilter, false),
			"subnets": computedObjectList("The subnets, sorted by `id`, which is the subnet's name. "+
				"That order is stable when the platform reorders them but not when one is added, "+
				"so reach an element with `for_each` rather than `subnets[0]`.",
				map[string]schema.Attribute{
					"id":             computedString("The subnet's name."),
					nameDisplayName:  readDisplayNameAttribute(),
					"tags":           listedTagsAttribute(),
					"cidr":           computedString("The allocated block. Empty until the subnet is `active`."),
					nameGateway:      computedString("Resolved gateway address, where one was allocated."),
					namePrefixLength: computedInt64("Allocation prefix length."),
					nameAddressPool: computedString("The pool the CIDR came from. Null on a " +
						"cluster-provisioned subnet, whose CIDR came from the cluster " +
						"lifecycle rather than a pool the tenant named."),
					nameState:     readStateAttribute(),
					nameClusterID: computedString("UID of the cluster that provisioned it, if any."),
					nameSelfLink:  readSelfLinkAttribute(),
				}),
			"cidrs": computedStringList("Just the allocated blocks, sorted by the subnet's `id`, at the same positions as `subnets`."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *subnetsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data subnetsModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	network := data.Network.ValueString()

	subnets, ok := listSubnets(ctx, d.meta, target, network, &resp.Diagnostics)
	if !ok {
		return
	}

	filter, diags := readObjectFilter(ctx, data.Tags, data.DisplayNameRegex, data.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.Subnets = []subnetSummaryModel{}
	for _, s := range subnets {
		tags := tagAnswerOfRequired(s.Tags)
		if !filter.keeps(filterSubject{tags: tags.tags, displayName: s.DisplayName, state: stateString(s.State)}) {
			continue
		}
		entry := subnetSummary(s)
		entry.Tags = tags.forList()
		data.Subnets = append(data.Subnets, entry)
	}

	sort.SliceStable(data.Subnets, func(i, j int) bool {
		return data.Subnets[i].ID.ValueString() < data.Subnets[j].ID.ValueString()
	})

	cidrs := make([]string, 0, len(data.Subnets))
	for _, s := range data.Subnets {
		cidrs = append(cidrs, s.CIDR.ValueString())
	}

	list, diags := types.ListValueFrom(ctx, types.StringType, cidrs)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	data.CIDRs = list

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
