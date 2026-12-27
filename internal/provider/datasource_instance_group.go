package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

var (
	_ datasource.DataSource              = (*instanceGroupDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*instanceGroupDataSource)(nil)
)

func newInstanceGroupDataSource() datasource.DataSource {
	return &instanceGroupDataSource{dataSourceBase: dataSourceBase{suffix: instanceGroupDataSourceSuffix}}
}

type instanceGroupDataSource struct{ dataSourceBase }

type instanceGroupDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	UID     types.String `tfsdk:"uid"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	ClusterType types.String `tfsdk:"cluster_type"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	SelfLink    types.String `tfsdk:"self_link"`

	State        types.String `tfsdk:"state"`
	StateMessage types.String `tfsdk:"state_message"`
	StateReason  types.String `tfsdk:"state_reason"`
	ExecutionID  types.String `tfsdk:"execution_id"`

	ProgressUpdatedAt types.String `tfsdk:"progress_updated_at"`

	SSHAccess types.Set `tfsdk:"ssh_access"`

	NodePools map[string]instanceGroupDataSourcePoolModel `tfsdk:"node_pools"`
	SecGroups []types.String                              `tfsdk:"security_groups"`
}

type instanceGroupDataSourcePoolModel struct {
	MachineType      types.String `tfsdk:"machine_type"`
	DesiredCount     types.Int64  `tfsdk:"desired_count"`
	ReadyCount       types.Int64  `tfsdk:"ready_count"`
	NotReadyCount    types.Int64  `tfsdk:"not_ready_count"`
	ReservationPhase types.String `tfsdk:"reservation_phase"`
}

func (d *instanceGroupDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One instance group, read rather than managed.\n\nUse it to reference a group another " +
			"configuration owns. The data source reports each pool's ready count and reservation phase. The " +
			"`" +
			ResourceName(instanceGroupResourceSuffix) +
			"` resource leaves out those changing values so provisioning progress doesn't appear as drift.",
		Attributes: map[string]schema.Attribute{
			"id":        requiredDataSourceID("Instance group name."),
			"uid":       uidDataSourceAttribute("instance group"),
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			nameClusterType: computedString("The bound ClusterType version, whose pools describe the hardware " +
				"this group is provisioned from."),
			nameDisplayName:  readDisplayNameAttribute(),
			nameDescription:  readDescriptionAttribute(),
			nameSelfLink:     computedString("Platform-defined reference to this instance group."),
			nameState:        computedString("Lifecycle state. `active` is settled."),
			nameStateMessage: computedString("The platform's own explanation of the current state."),
			nameStateReason: computedString("Machine-readable cause of the last recorded failure, such as " +
				"`INSUFFICIENT_CAPACITY`. Stable enough to branch on. Also set on a group that " +
				"settled back to `active` after a failed scale. Null when no failure is recorded."),
			nameExecutionID: computedString("The workflow execution behind an operation in progress, or behind " +
				"a recent failure. This is the handle to quote when asking the platform team what " +
				"happened. Null on a settled group that has nothing outstanding."),
			"progress_updated_at": computedString("When the per-pool progress in `node_pools` last moved, in RFC " +
				"3339. A value that stops advancing while the group is in flight is a stalled " +
				"reservation. Null before the platform first reports progress and again when the group settles."),
			nameNodePools: computedObjectMap("Per-pool status as the platform reports it, keyed by the ClusterType "+
				"pool name. `ready_count + not_ready_count` is the hosts a pool actually holds, so "+
				"`desired_count` minus that is a shortfall the platform could not fill.",
				map[string]schema.Attribute{
					"machine_type": computedString("The machine type behind the pool." +
						knownGap("A name only. A tenant can't read what hardware or image it is.")),
					"desired_count": computedInt64("Hosts asked for. Only a create or a scale changes it, so " +
						"it stays at the request when the platform found fewer hosts."),
					"ready_count": computedInt64("Hosts provisioned and usable now. Null when the platform " +
						"could not read the pool's reservation, never 0 in its place."),
					"not_ready_count": computedInt64("Hosts attached but not usable yet, or on their way out. " +
						"Null whenever `ready_count` is."),
					"reservation_phase": computedString("How far the hardware reservation behind this pool has got, while the group is in flight."),
				}),
			nameSSHAccess: schema.SetNestedAttribute{
				Computed: true,
				MarkdownDescription: "Linux users written onto every host in the group when it was created, " +
					"each with the public keys allowed to log in as that user. Null when the group was " +
					"created without any, or when the platform does not return them.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						nameUsername:         computedString(sshUsernameDescription),
						nameSSHPublicKeys:    computedStringList(sshPublicKeysDescription),
						nameSSHPublicKeyRefs: computedStringList(sshCredentialsDescription),
						"sudo":               computedString(sshSudoDescription),
						nameDisplayName:      computedString(sshDisplayNameDescription),
					},
				},
			},
			nameSecurityGroups: computedStringList("Security groups applied to the group's instances. Order is " +
				"significant: it is the order the fabric applies them in."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *instanceGroupDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data instanceGroupDataSourceModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	got, err := d.meta.instanceGroupScope().Client.GetInstanceGroup(ctx, target.region, target.project, data.ID.ValueString(), nil)
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "read the instance group", err)
		return
	}
	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	resp.Diagnostics.Append(data.fillGroup(ctx, got.Value)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (data *instanceGroupDataSourceModel) fillGroup(ctx context.Context, g instancegroup.Group) diag.Diagnostics {
	summary := instanceGroupSummary(g)
	data.UID = summary.UID
	data.ClusterType = summary.ClusterTypeResolved
	data.DisplayName = stringOrNull(g.DisplayName)
	data.Description = stringOrNull(g.Description)
	data.SelfLink = summary.SelfLink
	data.StateMessage = stringOrNull(g.StateMessage)
	data.ExecutionID = stringOrNull(g.ExecutionId)

	data.State = summary.State
	data.StateReason = enumOrNull(g.StateReason)
	data.ProgressUpdatedAt = timeOrNull(g.ProgressUpdatedAt)

	data.NodePools = make(map[string]instanceGroupDataSourcePoolModel, len(g.NodePools))
	for _, p := range g.NodePools {
		data.NodePools[p.NodePool] = instanceGroupDataSourcePoolModel{
			MachineType:      stringOrNull(p.MachineType),
			DesiredCount:     types.Int64Value(p.DesiredCount),
			ReadyCount:       int64OrNull(p.ReadyCount),
			NotReadyCount:    int64OrNull(p.NotReadyCount),
			ReservationPhase: enumOrNull(p.ReservationPhase),
		}
	}

	data.SecGroups = make([]types.String, 0, len(g.SecurityGroups))
	for _, s := range g.SecurityGroups {
		data.SecGroups = append(data.SecGroups, types.StringValue(s))
	}

	var diags diag.Diagnostics
	data.SSHAccess, diags = sshAccessValue(ctx, g.SshAccess)
	return diags
}
