package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ datasource.DataSource              = (*addressPoolsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*addressPoolsDataSource)(nil)
	_ datasource.DataSource              = (*addressPoolDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*addressPoolDataSource)(nil)
)

const (
	addressPoolDataSourceSuffix = nameAddressPool
)

func newAddressPoolsDataSource() datasource.DataSource {
	return &addressPoolsDataSource{dataSourceBase: dataSourceBase{suffix: addressPoolsDataSourceSuffix}}
}
func newAddressPoolDataSource() datasource.DataSource {
	return &addressPoolDataSource{dataSourceBase: dataSourceBase{suffix: addressPoolDataSourceSuffix}}
}

type addressPoolsDataSource struct{ dataSourceBase }
type addressPoolDataSource struct{ dataSourceBase }

type addressPoolEntryModel struct {
	ID              types.String `tfsdk:"id"`
	DisplayName     types.String `tfsdk:"display_name"`
	Description     types.String `tfsdk:"description"`
	IPVersion       types.String `tfsdk:"ip_version"`
	Prefixes        types.List   `tfsdk:"prefixes"`
	ExcludeRanges   types.List   `tfsdk:"exclude_ranges"`
	MinPrefixLength types.Int64  `tfsdk:"min_prefix_length"`
	MaxPrefixLength types.Int64  `tfsdk:"max_prefix_length"`
	Routable        types.Bool   `tfsdk:"routable"`
	State           types.String `tfsdk:"state"`
	SelfLink        types.String `tfsdk:"self_link"`
}

type addressPoolsModel struct {
	Region           types.String            `tfsdk:"region"`
	OnlyRoutable     types.Bool              `tfsdk:"only_routable"`
	DisplayNameRegex types.String            `tfsdk:"display_name_regex"`
	State            types.String            `tfsdk:"state"`
	AddressPools     []addressPoolEntryModel `tfsdk:"address_pools"`
	IDs              []string                `tfsdk:"ids"`
}

type addressPoolModel struct {
	Region types.String `tfsdk:"region"`
	addressPoolEntryModel
}

func addressPoolEntryAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"id":            computedString("The pool's name."),
		nameDisplayName: readDisplayNameAttribute(),
		nameDescription: readDescriptionAttribute(),
		nameIPVersion:   computedString("IP family of every prefix in the pool. IPv4 only, today."),
		"prefixes":      computedStringList("The blocks subnets are allocated from. Sorted lexically by prefix."),
		nameExcludeRanges: computedStringList("Addresses inside `prefixes` the operator has reserved. A subnet " +
			"allocated from this pool will never contain them. Sorted lexically by range."),
		"min_prefix_length": computedInt64("Smallest `prefix_length` a subnet may ask this pool for. " +
			"Defaults to `8` on IPv4."),
		"max_prefix_length": computedInt64("Largest `prefix_length` a subnet may ask this pool for. Defaults " +
			"to `30` on IPv4. If the operator raises the limit to `/32`, a subnet can hold one address, " +
			"such as a control-plane VIP."),
		"routable": computedBool("Whether subnets from this pool are reachable from outside the " +
			"tenant VPC. A subnet's `allocate_gateway` only takes effect on a routable pool."),
		nameState: computedString("Lifecycle state. A pool that is not `active` cannot be allocated from."),
		nameSelfLink: computedString("Platform-defined reference to this pool. **This is the value a `" +
			ResourceName(subnetResourceSuffix) + "` takes as its `address_pool`.**"),
	}
}

func (d *addressPoolsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every AddressPool in a region.\n\nOperators define the pools. There is no published list. Use " +
			"this data source to find the URI for a subnet's `address_pool`.\n\nRegion-scoped, not " +
			"project-scoped: a pool serves every project in its region.",
		Attributes: map[string]schema.Attribute{
			nameRegion: dataSourceRegionAttribute(),
			"only_routable": optionalDataSourceBool("Return only pools whose subnets are reachable from outside the " +
				"tenant VPC. Filtered in the provider, because the list operation takes no " +
				"filter, so every pool is fetched either way."),
			nameDisplayNameRegex: displayNameRegexAttribute("pools"),
			nameState:            stateFilterAttribute("pools", nameState, addressPoolStatesFilter, false),
			"address_pools": computedObjectList("The pools, sorted by `id`. The order survives an upstream reorder. Inserting a pool shifts the "+
				"indexes after it. Use `for_each` to address pools without depending on an index such as `[0]`.", addressPoolEntryAttributes()),
			"ids": computedStringList("Just the ids, for `for_each` and `contains`. Sorted by `id`, " +
				"the same order as `address_pools`."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *addressPoolsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data addressPoolsModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}

	pools, ok := listAddressPools(ctx, d.meta, region, &resp.Diagnostics)
	if !ok {
		return
	}

	sort.SliceStable(pools, func(i, j int) bool {
		return deref(pools[i].Id) < deref(pools[j].Id)
	})

	onlyRoutable := !data.OnlyRoutable.IsNull() && data.OnlyRoutable.ValueBool()
	filter, diags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, data.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.Region = types.StringValue(region)
	if onlyRoutable {
		pools = slices.DeleteFunc(pools, func(pool k0rdent.AddressPool) bool { return !pool.Routable })
	}
	data.AddressPools, diags = keptEntries(ctx, filter, pools, func(pool k0rdent.AddressPool) filterSubject {
		return filterSubject{displayName: pool.DisplayName, state: stateString(pool.State)}
	}, addressPoolEntryFrom)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.IDs = listedIDs(data.AddressPools, func(pool addressPoolEntryModel) types.String { return pool.ID })

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *addressPoolDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := addressPoolEntryAttributes()
	attrs["id"] = requiredDataSourceID("The pool's name.")
	attrs[nameRegion] = dataSourceRegionAttribute()

	resp.Schema = schema.Schema{
		MarkdownDescription: "One AddressPool, by name.\n\n" +
			"Use `" + ResourceName(addressPoolsDataSourceSuffix) + "` when the name is not known " +
			"ahead of time, or to pick by `routable`.",
		Attributes: attrs,
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *addressPoolDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data addressPoolModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}
	id := data.ID.ValueString()

	got, _, err := d.meta.addressPoolScope().Client.GetAddressPool(ctx, region, id)
	if errors.Is(err, k0rdent.ErrNotFound) {
		resp.Diagnostics.AddError(
			"No such address pool",
			fmt.Sprintf("No AddressPool named %q in region %q. Pools are operator-authored; `%s` "+
				"lists the ones this token can see.", id, region,
				ResourceName(addressPoolsDataSourceSuffix)),
		)
		return
	}
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "read the address pool", err)
		return
	}

	entry, diags := addressPoolEntryFrom(ctx, *got)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	data.addressPoolEntryModel = entry
	data.Region = types.StringValue(region)

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func addressPoolEntryFrom(ctx context.Context, p k0rdent.AddressPool) (addressPoolEntryModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	prefixes, d := types.ListValueFrom(ctx, types.StringType, slices.Sorted(slices.Values(p.Prefixes)))
	diags.Append(d...)

	excludes, d := stringListOrNull(ctx, presentList(slices.Sorted(slices.Values(p.ExcludeRanges))))
	diags.Append(d...)

	out := addressPoolEntryModel{
		ID:              types.StringValue(deref(p.Id)),
		DisplayName:     stringOrNull(p.DisplayName),
		Description:     stringOrNull(p.Description),
		IPVersion:       types.StringValue(string(p.IpVersion)),
		Prefixes:        prefixes,
		ExcludeRanges:   excludes,
		MinPrefixLength: int64OrNull(p.MinPrefixLength),
		MaxPrefixLength: int64OrNull(p.MaxPrefixLength),
		Routable:        types.BoolValue(p.Routable),
		State:           enumOrNull(p.State),
		SelfLink:        stringOrNull(p.SelfLink),
	}
	return out, diags
}
