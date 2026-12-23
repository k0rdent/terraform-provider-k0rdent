package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ datasource.DataSource              = (*clusterCandidatesDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterCandidatesDataSource)(nil)
)

type clusterCandidatesDataSource struct{ dataSourceBase }

type clusterCandidatesDataSourceModel struct {
	ID       types.String                `tfsdk:"id"`
	State    types.String                `tfsdk:"state"`
	Region   types.String                `tfsdk:"region"`
	Project  types.String                `tfsdk:"project"`
	Clusters []clusterCandidateDataModel `tfsdk:"clusters"`
}

type clusterCandidateDataModel struct {
	ID                   types.String `tfsdk:"id"`
	UID                  types.String `tfsdk:"uid"`
	State                types.String `tfsdk:"state"`
	Region               types.String `tfsdk:"region"`
	Project              types.String `tfsdk:"project"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`
}

func newClusterCandidatesDataSource() datasource.DataSource {
	return &clusterCandidatesDataSource{dataSourceBase: dataSourceBase{suffix: clusterDataSourceSuffix + "s"}}
}

func (d *clusterCandidatesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Zero or one Kubernetes cluster with an exact id in the configured region and project. " +
			"An absent or deleting cluster returns an empty list. This lets ordinary `import` and managed resource " +
			"`for_each` blocks skip adoption when the cluster doesn't exist. Provenance stays on the managed resource's " +
			"write-only `create_token`, so this read never receives or stores that token.",
		Attributes: map[string]schema.Attribute{
			"id": requiredDataSourceID("The cluster's exact id."),
			nameState: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Return the cluster only when its `state` is this value. Filtered in the " +
					"provider, on the one read of `id`. When the state differs, the list is empty.",
				Validators: []validator.String{stringvalidator.OneOf(enumStrings(k0rdent.ClusterStateValues()...)...)},
			},
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"clusters": computedObjectList("The matching cluster, or an empty list when nothing exists under this id.", map[string]schema.Attribute{
				"id":                     computedString("The cluster's exact id."),
				"uid":                    uidDataSourceAttribute(nameCluster),
				nameState:                readStateAttribute(),
				nameClusterCACertificate: computedString(clusterCACertificateDescription()),
				nameRegion:               computedString("The region the cluster was read in."),
				nameProject:              computedString("The project the cluster was read in."),
			}),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterCandidatesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterCandidatesDataSourceModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	data.Clusters = []clusterCandidateDataModel{}
	a := heldCluster{client: d.meta.Client, target: target, id: data.ID.ValueString()}.get(ctx)
	if a.kind == clusterUnreadable {
		addAPIError(&resp.Diagnostics, "read the cluster", a.response, a.raw, a.transport)
		return
	}
	if a.cluster != nil {
		state := stateString(a.cluster.State)
		if !goingAway(state) && (data.State.IsNull() || data.State.ValueString() == state) {
			ca, caErr := clusterCACertificateOf(a.cluster.ControlPlane)
			if caErr != nil {
				resp.Diagnostics.AddError("Invalid cluster CA certificate", caErr.Error())
			}
			data.Clusters = append(data.Clusters, clusterCandidateDataModel{
				ID: types.StringValue(data.ID.ValueString()), UID: uidValue(a.cluster.Uid),
				State:                types.StringValue(state),
				Region:               types.StringValue(target.region),
				Project:              types.StringValue(target.project),
				ClusterCACertificate: ca,
			})
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
