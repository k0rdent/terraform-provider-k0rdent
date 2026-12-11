package provider

import (
	"context"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
	subnetapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/subnet"
)

var (
	_ datasource.DataSource              = (*networkDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*networkDataSource)(nil)
	_ datasource.DataSource              = (*subnetDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*subnetDataSource)(nil)
	_ datasource.DataSource              = (*securityGroupDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*securityGroupDataSource)(nil)
	_ datasource.DataSource              = (*vpcPeeringDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*vpcPeeringDataSource)(nil)
)

const (
	networkDataSourceSuffix       = nameNetwork
	subnetDataSourceSuffix        = nameSubnet
	securityGroupDataSourceSuffix = "security_group"
	vpcPeeringDataSourceSuffix    = "vpc_peering"
)

func newNetworkDataSource() datasource.DataSource       { return &networkDataSource{} }
func newSubnetDataSource() datasource.DataSource        { return &subnetDataSource{} }
func newSecurityGroupDataSource() datasource.DataSource { return &securityGroupDataSource{} }
func newVPCPeeringDataSource() datasource.DataSource    { return &vpcPeeringDataSource{} }

type networkDataSource struct{ meta *Meta }
type subnetDataSource struct{ meta *Meta }
type securityGroupDataSource struct{ meta *Meta }
type vpcPeeringDataSource struct{ meta *Meta }

type networkDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	Type         types.String `tfsdk:"type"`
	DisplayName  types.String `tfsdk:"display_name"`
	Description  types.String `tfsdk:"description"`
	Tags         types.Map    `tfsdk:"tags"`
	VPC          types.String `tfsdk:"vpc"`
	ClusterID    types.String `tfsdk:"cluster_id"`
	State        types.String `tfsdk:"state"`
	StateMessage types.String `tfsdk:"state_message"`
	SelfLink     types.String `tfsdk:"self_link"`

	VlanID    types.String `tfsdk:"vlan_id"`
	MTU       types.Int64  `tfsdk:"mtu"`
	Partition types.String `tfsdk:"partition"`
	Pkey      types.String `tfsdk:"pkey"`
}

func (d *networkDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(networkDataSourceSuffix)
}

func (d *networkDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One network, by name, read rather than managed.\n\nUnlike the resource, this reads a " +
			"cluster-provisioned network as readily as a tenant one. These networks carry a `cluster_id`. " +
			"The tenant API can't write them. Look them up to place a workload beside a cluster's own " +
			"subnet.\n\nThe data source flattens fabric-specific values. It reports the resolved settings for " +
			"an existing network.",
		Attributes: map[string]schema.Attribute{
			"id":        schema.StringAttribute{Required: true, MarkdownDescription: "The network's name.", Validators: []validator.String{urlSafeIdentifier}},
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"type": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`evpn`, `infiniband` or `nvlink`. The other attributes depend on it.",
			},
			nameDisplayName: readDisplayNameAttribute(),
			nameDescription: readDescriptionAttribute(),
			"tags":          readTagsAttribute(),
			"vpc": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The fabric VPC this network attaches to, on a cluster-provisioned network.",
			},
			nameClusterID: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "UID of the cluster that provisioned it. Null on a network a " +
					"tenant created, set on one the cluster lifecycle owns. A network with this set " +
					"cannot be managed by the resource.",
			},
			nameState:        readStateAttribute(),
			nameStateMessage: schema.StringAttribute{Computed: true, MarkdownDescription: "The platform's own explanation of the state."},
			nameSelfLink:     readSelfLinkAttribute(),
			"vlan_id": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The VLAN id the platform reports, on an EVPN network. It reads " +
					"`auto` for a network created with `vlan_id = \"auto\"`, because the API reports the id " +
					"as configured.",
			},
			"mtu":         schema.Int64Attribute{Computed: true, MarkdownDescription: "MTU, on an EVPN network."},
			namePartition: schema.StringAttribute{Computed: true, MarkdownDescription: "Partition, on an InfiniBand network."},
			"pkey": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The partition key the platform reports, on an InfiniBand network. " +
					"Null when the network was created without one, because the API doesn't report a PKey it allocates.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *networkDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *networkDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data networkDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	got, httpResp, body, err := sdkResult(d.meta.networkScope().Client.GetNetwork(ctx, target.region, target.project, data.ID.ValueString()))
	if got == nil {
		addAPIError(&resp.Diagnostics, "read the network", httpResp, body, err)
		return
	}

	view, err := knownNetwork(*got)
	if err != nil {
		resp.Diagnostics.AddError("The network could not be read", redactDiagnosticText(err.Error()))
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.Type = types.StringValue(view.Type)
	data.ID = types.StringValue(view.ID)
	data.DisplayName = stringOrNull(view.DisplayName)
	data.Description = stringOrNull(view.Description)
	data.VPC = stringOrNull(view.VPC)
	data.ClusterID = stringOrNull(view.ClusterID)
	data.SelfLink = stringOrNull(view.SelfLink)
	data.StateMessage = stringOrNull(view.StateMessage)
	data.State = types.StringNull()
	if view.State != "" {
		data.State = types.StringValue(view.State)
	}

	data.Tags = tagAnswerOf(view.Tags).forDataSource()

	data.VlanID, data.MTU = types.StringNull(), types.Int64Null()
	data.Partition, data.Pkey = types.StringNull(), types.StringNull()
	evpn, isEVPN := view.AsEVPN()
	ib, isInfiniBand := view.AsInfiniBand()
	switch {
	case isEVPN:
		data.MTU = int64OrNull(evpn.Mtu)
		if evpn.Vlan != nil {
			data.VlanID = stringOrNull(evpn.Vlan.Id)
		}
	case isInfiniBand:
		data.Partition = stringOrNull(ib.Infiniband.Partition)
		data.Pkey = stringOrNull(ib.Infiniband.Pkey)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

type subnetDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	Network types.String `tfsdk:"network"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	CIDR          types.String   `tfsdk:"cidr"`
	Gateway       types.String   `tfsdk:"gateway"`
	PrefixLength  types.Int64    `tfsdk:"prefix_length"`
	IPVersion     types.String   `tfsdk:"ip_version"`
	AddressPool   types.String   `tfsdk:"address_pool"`
	ExcludeRanges []types.String `tfsdk:"exclude_ranges"`
	DisplayName   types.String   `tfsdk:"display_name"`
	Description   types.String   `tfsdk:"description"`
	ClusterID     types.String   `tfsdk:"cluster_id"`
	Tags          types.Map      `tfsdk:"tags"`
	State         types.String   `tfsdk:"state"`
	StateMessage  types.String   `tfsdk:"state_message"`
	StateReason   types.String   `tfsdk:"state_reason"`
	SelfLink      types.String   `tfsdk:"self_link"`
}

func (d *subnetDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(subnetDataSourceSuffix)
}

func (d *subnetDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One subnet, by name, read rather than managed.\n\nRead this data source to find the subnet's " +
			"CIDR. The platform selects it from an address pool. A configuration routing to an existing " +
			"subnet can read the assigned block here.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Required: true, MarkdownDescription: "The subnet's name.", Validators: []validator.String{urlSafeIdentifier}},
			nameNetwork: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The network the subnet belongs to. Subnet names are unique within a network, not within a project.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameRegion:       dataSourceRegionAttribute(),
			nameProject:      dataSourceProjectAttribute(),
			"cidr":           schema.StringAttribute{Computed: true, MarkdownDescription: "The block the platform allocated."},
			nameGateway:      schema.StringAttribute{Computed: true, MarkdownDescription: "Gateway address, where the pool is routable and one was allocated."},
			namePrefixLength: schema.Int64Attribute{Computed: true, MarkdownDescription: "Prefix length of `cidr`."},
			nameIPVersion:    schema.StringAttribute{Computed: true, MarkdownDescription: "IP family of the block."},
			nameAddressPool:  schema.StringAttribute{Computed: true, MarkdownDescription: "The pool the block came from."},
			nameExcludeRanges: schema.ListAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Addresses inside the block that are not allocatable.",
			},
			nameDisplayName: readDisplayNameAttribute(),
			nameDescription: readDescriptionAttribute(),
			nameClusterID: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "UID of the cluster that provisioned it, on a subnet the cluster lifecycle owns.",
			},
			"tags":           readTagsAttribute(),
			nameState:        readStateAttribute(),
			nameStateMessage: schema.StringAttribute{Computed: true, MarkdownDescription: "The platform's own explanation of the state. Read it, do not branch on it."},
			nameStateReason: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Machine-readable cause of a `failed` state, such as " +
					"`INVALID_CONFIGURATION`. Stable enough to branch on. Null when no failure is recorded.",
			},
			nameSelfLink: readSelfLinkAttribute(),
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *subnetDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *subnetDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data subnetDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	got, err := d.meta.networkScope().Client.GetSubnet(ctx, target.region, target.project,
		data.Network.ValueString(), data.ID.ValueString())
	subnet := got.GetJSON200()
	if err != nil || subnet == nil {
		httpResp, body := got.HTTPResult()
		addAPIError(&resp.Diagnostics, "read the subnet", httpResp, body, err)
		return
	}
	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.fillSubnet(*subnet)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (data *subnetDataSourceModel) fill(s k0rdent.Subnet) diag.Diagnostics {
	data.fillSubnet(subnetapi.FromWire(s))
	return nil
}

func (data *subnetDataSourceModel) fillSubnet(s network.Subnet) {
	observed := subnetSummary(s)
	data.CIDR, data.Gateway, data.PrefixLength = observed.CIDR, observed.Gateway, observed.PrefixLength
	data.AddressPool, data.DisplayName = observed.AddressPool, observed.DisplayName
	data.ClusterID, data.SelfLink, data.State = observed.ClusterID, observed.SelfLink, observed.State
	data.Description = stringOrNull(s.Description)
	data.StateMessage = stringOrNull(s.StateMessage)
	data.StateReason = enumOrNull(s.StateReason)
	data.Tags = tagAnswerOfRequired(s.Tags).forDataSource()
	data.IPVersion = enumOrNull(s.IpVersion)

	data.ExcludeRanges = []types.String{}
	for _, r := range s.ExcludeRanges {
		data.ExcludeRanges = append(data.ExcludeRanges, types.StringValue(r))
	}
}

type securityGroupDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	DisplayName  types.String `tfsdk:"display_name"`
	Description  types.String `tfsdk:"description"`
	OwnerID      types.String `tfsdk:"owner_id"`
	StatusReason types.String `tfsdk:"status_reason"`
	securityGroupReadFields

	Ingress []ruleModel `tfsdk:"ingress"`
	Egress  []ruleModel `tfsdk:"egress"`
}

func (d *securityGroupDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(securityGroupDataSourceSuffix)
}

func (d *securityGroupDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	rules, err := ruleDataSourceAttributes(ruleAttributes())
	if err != nil {
		resp.Diagnostics.AddError("Could not describe security group rules", err.Error())
		return
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "One security group, by name, read rather than managed.\n\n`owner_kind` is the attribute to read " +
			"before doing anything with the result. `vpc` marks a platform-owned default group. You can't " +
			"change or delete it. Bind it only to the VPC named by `owner_id`. Bind it back to its own VPC " +
			"to keep it alongside your groups. Apply refuses a binding to any other VPC.\n\n`ingress` and " +
			"`egress` are the group's own rules, in the order they're matched. A VPC's default group can't " +
			"be managed, so this is how to read what it allows. A group is rarely all that filters an " +
			"interface: the `" +
			ResourceName("effective_security_groups") +
			"` data source says which groups reach one, and in what order.",
		Attributes: map[string]schema.Attribute{
			"id":            schema.StringAttribute{Required: true, MarkdownDescription: "The group's name.", Validators: []validator.String{urlSafeIdentifier}},
			nameRegion:      dataSourceRegionAttribute(),
			nameProject:     dataSourceProjectAttribute(),
			nameDisplayName: readDisplayNameAttribute(),
			nameDescription: readDescriptionAttribute(),
			nameRuleCount:   schema.Int64Attribute{Computed: true, MarkdownDescription: "How many rules the group holds."},
			nameOwnerKind: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "`vpc` on a VPC's default group, which the platform owns and " +
					"a tenant can't modify through the API. Null on a group a tenant created.",
			},
			"owner_id": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "UID of the owning resource: the VPC's `uid` when `owner_kind` " +
					"is `vpc`. Null on a group a tenant created.",
			},
			nameState:       readStateAttribute(),
			"status_reason": schema.StringAttribute{Computed: true, MarkdownDescription: "Why the group is in this state, where the platform gives a reason."},
			nameSelfLink:    readSelfLinkAttribute(),
			nameIngress: schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: ingressRulesDescription,
				NestedObject:        schema.NestedAttributeObject{Attributes: rules},
			},
			nameEgress: schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: egressRulesDescription,
				NestedObject:        schema.NestedAttributeObject{Attributes: maps.Clone(rules)},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func ruleDataSourceAttributes(rules map[string]rschema.Attribute) (map[string]schema.Attribute, error) {
	out := make(map[string]schema.Attribute, len(rules))
	for name, attr := range rules {
		s, ok := attr.(rschema.StringAttribute)
		if !ok {
			return nil, fmt.Errorf("rule attribute %q is a %T, which the data source can't mirror", name, attr)
		}
		out[name] = schema.StringAttribute{Computed: true, MarkdownDescription: s.MarkdownDescription}
	}
	return out, nil
}

func (d *securityGroupDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *securityGroupDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data securityGroupDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	group, httpResp, body, err := securityGroupReader(d.meta, target, data.ID.ValueString())(ctx)
	if err != nil || group == nil {
		addAPIError(&resp.Diagnostics, "read the security group", httpResp, body, err)
		return
	}
	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.fillGroup(*group)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (data *securityGroupDataSourceModel) fill(g k0rdent.SecurityGroup) {
	data.fillGroup(securitygroup.FromWire(g))
}

func (data *securityGroupDataSourceModel) fillGroup(g securitygroup.Group) {
	data.securityGroupReadFields = securityGroupFieldsFrom(g)
	data.DisplayName = stringOrNull(g.DisplayName)
	data.Description = stringOrNull(g.Description)
	data.StatusReason = stringOrNull(g.StatusReason)
	data.OwnerID = uidValue(g.OwnerId)

	data.Ingress = append([]ruleModel{}, rulesFrom(g.Rules.Ingress, nil)...)
	data.Egress = append([]ruleModel{}, rulesFrom(g.Rules.Egress, nil)...)
}

type vpcPeeringDataSourceModel struct {
	peeringReadFields

	ID       types.String `tfsdk:"id"`
	VPC      types.String `tfsdk:"vpc"`
	LocalVPC types.String `tfsdk:"local_vpc"`
	Region   types.String `tfsdk:"region"`
	Project  types.String `tfsdk:"project"`

	DisplayName  types.String `tfsdk:"display_name"`
	Description  types.String `tfsdk:"description"`
	Tags         types.Map    `tfsdk:"tags"`
	StateMessage types.String `tfsdk:"state_message"`
}

func (d *vpcPeeringDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(vpcPeeringDataSourceSuffix)
}

func (d *vpcPeeringDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One VPC peering, by name, read rather than managed.\n\nA peering joins two VPCs. The platform " +
			"creates each VPC with a cluster or instance group. The two sides often belong to different " +
			"configurations. This is how the side that did not create it sees whether it is established.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Required: true, MarkdownDescription: "The peering's name.", Validators: []validator.String{urlSafeIdentifier}},
			"vpc": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The VPC the peering is read from. A peering is addressed under one of its two VPCs.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameRegion:       dataSourceRegionAttribute(),
			nameProject:      dataSourceProjectAttribute(),
			"local_vpc":      schema.StringAttribute{Computed: true, MarkdownDescription: "The VPC this peering is defined on."},
			nameRemoteVPC:    schema.StringAttribute{Computed: true, MarkdownDescription: "The VPC on the other side."},
			nameDisplayName:  readDisplayNameAttribute(),
			nameDescription:  readDescriptionAttribute(),
			"tags":           readTagsAttribute(),
			nameState:        schema.StringAttribute{Computed: true, MarkdownDescription: "Lifecycle state. `active` means traffic is carried."},
			nameStateMessage: schema.StringAttribute{Computed: true, MarkdownDescription: "The platform's own explanation of the state."},
			nameSelfLink:     readSelfLinkAttribute(),
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *vpcPeeringDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *vpcPeeringDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data vpcPeeringDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	got, httpResp, body, err := vpcPeeringReader(d.meta, target, data.VPC.ValueString(), data.ID.ValueString())(ctx)
	if err != nil || got == nil {
		addAPIError(&resp.Diagnostics, "read the VPC peering", httpResp, body, err)
		return
	}
	p := *got

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.peeringReadFields = peeringFieldsFrom(p)
	data.LocalVPC = stringOrNull(p.LocalVpc)
	data.DisplayName = stringOrNull(p.DisplayName)
	data.Description = stringOrNull(p.Description)
	data.StateMessage = stringOrNull(p.StateMessage)

	data.Tags = tagAnswerOf(p.Tags).forDataSource()

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
