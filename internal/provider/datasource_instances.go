package provider

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

var (
	_ datasource.DataSource                     = (*instancesDataSource)(nil)
	_ datasource.DataSourceWithConfigure        = (*instancesDataSource)(nil)
	_ datasource.DataSourceWithConfigValidators = (*instancesDataSource)(nil)
)

const instancePageSize = 200

func newInstancesDataSource() datasource.DataSource {
	return &instancesDataSource{dataSourceBase: dataSourceBase{suffix: instancesDataSourceSuffix}}
}

type instancesDataSource struct{ dataSourceBase }

type instanceScope struct {
	Client instance.Operations
}

func (m *Meta) instanceScope() instanceScope {
	return instanceScope{Client: instance.Operations{Wire: m.Client.ClientInterface}}
}

type instancesModel struct {
	ClusterUID    types.String         `tfsdk:"cluster_uid"`
	Region        types.String         `tfsdk:"region"`
	Project       types.String         `tfsdk:"project"`
	InstanceGroup types.String         `tfsdk:"instance_group"`
	NodePool      types.String         `tfsdk:"node_pool"`
	State         types.String         `tfsdk:"state"`
	Instances     []instanceEntryModel `tfsdk:"instances"`
	IDs           []string             `tfsdk:"ids"`
}

type instanceEntryModel struct {
	ClusterUID        types.String             `tfsdk:"cluster_uid"`
	NodePoolUID       types.String             `tfsdk:"node_pool_uid"`
	ID                types.String             `tfsdk:"id"`
	UID               types.String             `tfsdk:"uid"`
	InstanceGroup     types.String             `tfsdk:"instance_group"`
	NodePool          types.String             `tfsdk:"node_pool"`
	ServerSlug        types.String             `tfsdk:"server_slug"`
	Hostname          types.String             `tfsdk:"hostname"`
	State             types.String             `tfsdk:"state"`
	StateMessage      types.String             `tfsdk:"state_message"`
	Health            types.String             `tfsdk:"health"`
	PowerActionError  types.String             `tfsdk:"last_power_action_error"`
	CreatedAt         types.String             `tfsdk:"created_at"`
	SelfLink          types.String             `tfsdk:"self_link"`
	NetworkInterfaces []instanceInterfaceModel `tfsdk:"network_interfaces"`
	Inventory         *instanceInventoryModel  `tfsdk:"inventory"`
}

type instanceInterfaceModel struct {
	Type        types.String   `tfsdk:"type"`
	MacAddress  types.String   `tfsdk:"mac_address"`
	GUID        types.String   `tfsdk:"guid"`
	IPAddresses []types.String `tfsdk:"ip_addresses"`
}

func instanceAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"inventory":     instanceInventoryAttribute(),
		"uid":           computedString("The same identity as `id`, in UUID form."),
		"cluster_uid":   computedString("UUID of the owning cluster. Null for an instance group host."),
		"node_pool_uid": computedString("UUID of this owner's node pool. Null when the platform omits it. Pool names can repeat across owners."),
		nameInstanceGroup: computedString("Id of the instance group that holds this host, the value a " +
			"file store grant's `ref` takes. Null for a cluster host."),
		nameNodePool:  computedString("ID of the node pool in the owning cluster or instance group."),
		"server_slug": computedString("The host's registered name."),
		"hostname":    computedString("The host's effective hostname right now. Usually `server_slug`."),
		nameState: computedString("Lifecycle state, read from the host on every request: " +
			"`not_provisioned`, `provisioning`, `running`, `deprovisioning`, `deleting`, " +
			"`degraded` or `unknown`."),
		nameStateMessage: computedString("Why the instance is in `state`. Null while `running`."),
		"health": computedString("Host health as the infrastructure service observes it: " +
			"`healthy`, `degraded`, `unhealthy` or `unknown`. Separate from `state`: a " +
			"`running` host can be `unhealthy`."),
		"last_power_action_error": computedString("The reported reason the most recent machine power operation failed, when a failure is " +
			"known. It can cover an action from `" +
			ResourceName(instancePowerActionSuffix) +
			"`, a direct operator action or an operator reset of the BMC. So a failure here can be one this " +
			"configuration never asked for. Null when the outcome is unknown or the operation succeeded. " +
			"The platform doesn't report success. Separate from `state`."),
		nameCreatedAt: computedString("When the instance was created, as RFC 3339."),
		nameSelfLink:  computedString("Platform-defined reference to this instance."),
		"network_interfaces": computedObjectList("The host's runtime network interfaces, as the infrastructure "+
			"service reports them now. Empty until the host is provisioned. An Ethernet "+
			"interface carries `mac_address` and an InfiniBand one carries `guid`, the two "+
			"values a `"+ResourceName(fileStoreResourceSuffix)+"` grant's "+
			"`consumers.network` takes to narrow it to one interface. Sorted by type, MAC address, "+
			"GUID and IP addresses. Interfaces can move when the host's network details change. "+
			"Use a MAC address or GUID to pick a specific interface.",
			map[string]schema.Attribute{
				"type": computedString("`ethernet` or `infiniband`."),
				nameMACAddress: computedString("Hardware address of an Ethernet interface, in the " +
					"colon-separated form a file store grant's `mac_address` takes. Null " +
					"on InfiniBand."),
				"guid": computedString("GUID of an InfiniBand interface, in the `0x`-prefixed " +
					"form a file store grant's `guid` takes. Null on Ethernet."),
				"ip_addresses": computedStringList("Addresses assigned to the interface now, sorted as text."),
			}),
	}
}

func instanceEntryOf(in instance.Observation) instanceEntryModel {
	e := instanceEntryModel{
		ID:                stringOrNull(in.Id),
		UID:               uidValue(in.Uid),
		ClusterUID:        uidValue(in.ClusterUuid),
		NodePoolUID:       uidValue(in.NodePoolUuid),
		InstanceGroup:     stringOrNull(in.InstanceGroupId),
		NodePool:          stringOrNull(in.NodePool),
		ServerSlug:        stringOrNull(in.ServerSlug),
		Hostname:          stringOrNull(in.Hostname),
		State:             enumOrNull(in.State),
		StateMessage:      stringOrNull(in.StateMessage),
		Health:            enumOrNull(in.HealthState()),
		PowerActionError:  stringOrNull(in.LastPowerActionError),
		CreatedAt:         timeOrNull(in.CreatedAt),
		SelfLink:          stringOrNull(in.SelfLink),
		NetworkInterfaces: []instanceInterfaceModel{},
		Inventory:         instanceInventoryOf(in.Inventory),
	}
	for _, nic := range derefOrNil(in.NetworkConfiguration) {
		ips := []types.String{}
		for _, ip := range slices.Sorted(slices.Values(derefOrNil(nic.IpAddresses))) {
			ips = append(ips, types.StringValue(ip))
		}
		e.NetworkInterfaces = append(e.NetworkInterfaces, instanceInterfaceModel{
			Type:        types.StringValue(string(nic.Type)),
			MacAddress:  stringOrNull(nic.MacAddress),
			GUID:        stringOrNull(nic.Guid),
			IPAddresses: ips,
		})
	}
	slices.SortFunc(e.NetworkInterfaces, compareInstanceInterfaces)
	return e
}

func compareInstanceInterfaces(a, b instanceInterfaceModel) int {
	if order := cmp.Or(cmp.Compare(a.Type.ValueString(), b.Type.ValueString()),
		compareInterfaceIdentifier(a.MacAddress, b.MacAddress), compareInterfaceIdentifier(a.GUID, b.GUID)); order != 0 {
		return order
	}
	return slices.CompareFunc(a.IPAddresses, b.IPAddresses, func(a, b types.String) int {
		return cmp.Compare(a.ValueString(), b.ValueString())
	})
}

func compareInterfaceIdentifier(a, b types.String) int {
	av, bv := a.ValueString(), b.ValueString()
	switch {
	case av == "" && bv != "", a.IsNull() && !b.IsNull():
		return 1
	case bv == "" && av != "", b.IsNull() && !a.IsNull():
		return -1
	default:
		return cmp.Compare(av, bv)
	}
}

func (d *instancesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	entry := instanceAttributes()
	entry["id"] = computedString("The instance id.")
	resp.Schema = schema.Schema{
		MarkdownDescription: "Hosts in a project's clusters and instance groups.\n\n" +
			"Set `cluster_uid` to select one cluster even if its ID gets reused. Each host's `node_pool` and " +
			"`node_pool_uid` identify its pool. The platform doesn't guarantee that `hostname` matches a Kubernetes Node name.\n\n" +
			"For instance groups, a host's " +
			"`mac_address` or `guid` narrows a `" + ResourceName(fileStoreResourceSuffix) + "` " +
			"grant to one interface.",
		Attributes: map[string]schema.Attribute{
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"cluster_uid": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Return only hosts owned by the cluster with this UUID. Use the cluster's `uid`. Each host has one owner, so omit `instance_group`.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(uuidPattern, "must be a cluster UUID"),
				},
			},
			nameInstanceGroup: optionalDataSourceID("Only return the hosts of the instance group with this id. Filtered by the platform."),
			nameNodePool: optionalDataSourceID("Only return the hosts provisioned into a node pool with this name. " +
				"Pool names come from the ClusterType, so on its own this matches that pool in " +
				"every cluster and group. Set `cluster_uid` or `instance_group` to select one owner's pool."),
			nameState: func() schema.StringAttribute {
				a := stateFilterAttribute("hosts", nameState, instanceStatesFilter, true)
				a.MarkdownDescription += " `deleted` returns the records the platform keeps for deleted instances. The platform enables " +
					"`showDeleted` for this state. An ordinary read omits those records. Those records are never " +
					"reaped, so a long-lived group can return many."
				return a
			}(),
			"instances": computedObjectList("The instances, sorted by `id`. That order is stable across reads "+
				"but not across a scale, so reach an element with `for_each` rather than "+
				"`instances[0]`.", entry),
			"ids": computedStringList("Just the ids, for `for_each` and `contains`. Sorted by `id`, at the same positions as `instances`."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *instancesDataSource) ConfigValidators(context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.Conflicting(path.MatchRoot("cluster_uid"), path.MatchRoot(nameInstanceGroup)),
	}
}

func (d *instancesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data instancesModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	pager := cappedPager(instancePageSize)
	filter := instance.CatalogFilter{
		InstanceGroup: optionalString(data.InstanceGroup),
		NodePool:      optionalString(data.NodePool),
		State:         data.State.ValueString(),
	}

	if raw, ok := known(data.ClusterUID); ok {
		uid, err := uuid.Parse(raw)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("cluster_uid"), "Invalid cluster UID", "Use the UUID from the cluster's `uid` attribute.")
			return
		}
		filter.ClusterUID = &uid
	}

	scope := d.meta.instanceScope()
	rows := filter.Items(ctx, pager.size, pager.maxPages,
		func(ctx context.Context, query *k0rdent.ListInstancesParams) (instance.Page, error) {
			return scope.Client.ListInstances(ctx, target.region, target.project, query)
		})
	entries, err := instance.CollectByID(rows, instanceEntryOf, func(row instanceEntryModel) string { return row.ID.ValueString() })
	if err != nil {
		addListError(&resp.Diagnostics, "instances", catalogLimitError(err, instance.ErrPageLimit, "instances", pager.maxPages))
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.Instances = entries

	data.IDs = listedIDs(data.Instances, func(in instanceEntryModel) types.String { return in.ID })

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
