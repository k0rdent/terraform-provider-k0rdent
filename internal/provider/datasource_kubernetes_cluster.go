package provider

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

var (
	_ datasource.DataSource              = (*clusterDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterDataSource)(nil)
)

func newClusterDataSource() datasource.DataSource {
	return &clusterDataSource{dataSourceBase: dataSourceBase{suffix: clusterDataSourceSuffix}}
}

type clusterDataSource struct{ dataSourceBase }

type clusterDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	UID     types.String `tfsdk:"uid"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	ClusterType     types.String `tfsdk:"cluster_type"`
	ClusterTypeName types.String `tfsdk:"cluster_type_name"`
	K8sVersion      types.String `tfsdk:"kubernetes_version"`
	DisplayName     types.String `tfsdk:"display_name"`
	Description     types.String `tfsdk:"description"`
	Tags            types.Map    `tfsdk:"tags"`
	SelfLink        types.String `tfsdk:"self_link"`

	State        types.String `tfsdk:"state"`
	StateMessage types.String `tfsdk:"state_message"`
	StateReason  types.String `tfsdk:"state_reason"`
	HealthState  types.String `tfsdk:"health_state"`
	HealthReason types.String `tfsdk:"health_reason"`

	APIEndpoint          types.String `tfsdk:"api_endpoint"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`

	ControlPlaneState      types.String `tfsdk:"control_plane_state"`
	ControlPlaneMessage    types.String `tfsdk:"control_plane_message"`
	ControlPlaneVersion    types.String `tfsdk:"control_plane_version"`
	ControlPlaneDesired    types.Int64  `tfsdk:"control_plane_desired_replicas"`
	ControlPlaneReadyCount types.Int64  `tfsdk:"control_plane_ready_replicas"`

	NextAvailableClusterTypeVersion types.String           `tfsdk:"next_available_cluster_type_version"`
	UpgradeTargetVersionID          types.String           `tfsdk:"upgrade_target_version_id"`
	Operation                       *clusterOperationModel `tfsdk:"operation"`

	NodeCount types.Int64                           `tfsdk:"node_count"`
	NodePools map[string]clusterDataSourcePoolModel `tfsdk:"node_pools"`
	SecGroups []types.String                        `tfsdk:"security_groups"`
}

type clusterOperationModel struct {
	ExecutionID     types.String `tfsdk:"execution_id"`
	Status          types.String `tfsdk:"status"`
	Reason          types.String `tfsdk:"reason"`
	Message         types.String `tfsdk:"message"`
	StartedAt       types.String `tfsdk:"started_at"`
	CompletedAt     types.String `tfsdk:"completed_at"`
	PercentComplete types.Int64  `tfsdk:"percent_complete"`
	CurrentStage    types.String `tfsdk:"current_stage"`
}

type clusterDataSourcePoolModel struct {
	DisplayName     types.String `tfsdk:"display_name"`
	NodeCount       types.Int64  `tfsdk:"node_count"`
	TargetNodeCount types.Int64  `tfsdk:"target_node_count"`
}

func (d *clusterDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One Kubernetes cluster, read rather than managed.\n\nUse it to reference a cluster another " +
			"configuration owns, without taking ownership of it. The data source reports health, control " +
			"plane state, the platform's state message and the current operation. The `" +
			ResourceName(clusterResourceSuffix) +
			"` resource omits these observations so changes don't appear as drift.\n\nAn upgrade in progress " +
			"shows as `upgrade_target_version_id`, with its phase and start time under `operation`.",
		Attributes: map[string]schema.Attribute{
			"id":        requiredDataSourceID("The cluster's name, which is its id."),
			"uid":       uidDataSourceAttribute(nameCluster),
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			nameClusterType: computedString("The ClusterType version this cluster is bound to, as the platform " +
				"reports it. Normally the pinned `/versions/{id}` form even where an unversioned " +
				"reference was supplied at creation."),
			nameKubernetesVersion: computedString("The Kubernetes version the bound ClusterType version carries, " +
				"such as `v1.35.1+k0s.0`, read from that version's `k8s.k0sVersion`. It's the " +
				"version the cluster is bound to: `control_plane_version` is what a hosted control " +
				"plane runs, and lags it while an upgrade rolls out. Null when the bound version " +
				"carries no Kubernetes configuration, or the platform no longer finds it."),
			"cluster_type_name": computedString("Display name of the bound ClusterType version, as of binding."),
			nameDisplayName:     readDisplayNameAttribute(),
			nameDescription:     readDescriptionAttribute(),
			"tags":              readTagsAttribute(),
			nameSelfLink:        computedString("Platform-defined reference to this cluster."),
			nameState:           computedString("Lifecycle state. `active` is settled and usable."),
			nameStateMessage: computedString("The platform's own explanation of the current state. Null when " +
				"there is nothing to explain."),
			nameStateReason: computedString("Machine-readable cause of the last recorded failure, such as " +
				"`INSUFFICIENT_CAPACITY`. Stable enough to branch on, unlike `state_message`. Also set " +
				"on a cluster that settled back to `active` after a refused scale. Null when no failure " +
				"is recorded."),
			"health_state": computedString("Observed health, which is reported separately from `state` and " +
				"never drives it. `unknown` until the platform first reports it."),
			"health_reason":          computedString("Why the health is what it is. Null when healthy."),
			nameAPIEndpoint:          computedString(apiEndpointDescription()),
			nameClusterCACertificate: computedString(clusterCACertificateDescription()),
			"control_plane_state": computedString("The platform's judgement of a hosted control plane: `ready`, " +
				"`provisioning`, `progressing`, `degraded`, `unavailable`, `deleting` or `unknown`. " +
				"`ready` means the tenant API server answers. `progressing` covers both a scale and " +
				"a version rollout. Compare `control_plane_version` with the bound ClusterType " +
				"version to tell them apart. Null until a hosted control plane has been observed, " +
				"and always null on a standalone one."),
			"control_plane_message": computedString("Why `control_plane_state` is what it is. Free text to show, not to " +
				"parse. Null whenever `control_plane_state` is."),
			"control_plane_version": computedString("The version the hosted control plane is actually running. It lags " +
				"the bound ClusterType version while an upgrade rolls out. Empty until a replica " +
				"is ready, and null whenever `control_plane_state` is."),
			"control_plane_desired_replicas": computedInt64("Control plane replicas the hosted control plane's spec asks for. " +
				"Null whenever `control_plane_state` is."),
			"control_plane_ready_replicas": computedInt64("Control plane replicas passing their readiness probe, to read " +
				"against `control_plane_desired_replicas`. Null whenever `control_plane_state` is, " +
				"and a 0 here is a real reading."),
			"next_available_cluster_type_version": computedString("The ClusterType version this cluster could move to, when one is " +
				"available. Null when it is on the latest."),
			"upgrade_target_version_id": computedString("Id of the ClusterType version an upgrade in flight is moving to. " +
				"Null when no upgrade is in flight. On success, `cluster_type` moves to this version. " +
				"On failure, the target clears and `cluster_type` stays at the prior version."),
			nameOperation: computedObject("The cluster's current or last lifecycle operation: a create, a "+
				"scale, an upgrade or a delete. This is where an upgrade's phase and start time "+
				"are read. Null on a cluster that has never run one.",
				map[string]schema.Attribute{
					nameExecutionID: computedString("Identifier of the operation, stable for its lifetime. Quote it when asking the platform team what happened."),
					nameStatus: computedString("`running`, `succeeded`, `failed` or `cancelled`. Not final: " +
						"a cluster the platform force-failed can still converge and move this back to " +
						"`succeeded`."),
					nameReason: computedString("Machine-readable cause, such as `TIMEOUT`. Stable enough to branch on. Null when none is recorded."),
					"message":  computedString("The platform's own detail about the operation. Read it, do not branch on it."),
					"started_at": computedString("When the operation began, in RFC 3339. Subtract it from " +
						"`plantimestamp()` for how long it has been running. Null on an operation " +
						"older than the field."),
					"completed_at": computedString("When the operation ended, in RFC 3339. Null while it runs, " +
						"and also on an operation older than the field, so read `status` to know " +
						"whether it is still going."),
					"percent_complete": computedInt64("Share of the operation's stages done or skipped, rounded down. Null when the platform reports no stages."),
					"current_stage": computedString("Key of the stage in progress, else the stage that failed, " +
						"else the next one pending, such as `reserving-hardware`. Null when none " +
						"applies."),
				}),
			nameNodeCount: computedInt64("Total nodes across every pool the cluster has."),
			nameNodePools: computedObjectMap("Every pool the platform created, including the ones a "+
				"configuration did not name, keyed by pool slug: the same key a cluster's "+
				"`node_pool` map uses.",
				map[string]schema.Attribute{
					nameDisplayName: computedString("Display name, resolved from the ClusterType's pool."),
					nameNodeCount:   computedInt64("Settled number of nodes in the pool."),
					"target_node_count": computedInt64("Desired count while a scale is in flight. Null when " +
						"the pool is idle, in which case `node_count` is the whole story."),
				}),
			nameSecurityGroups: computedStringList("Security groups applied to the cluster's instances. Order is " +
				"significant: it is the order the fabric applies them in."),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterDataSourceModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	includeStages := true
	got, httpResp, body, err := sdkResult(d.meta.clusterScope().Client.GetCluster(ctx, target.region, target.project, data.ID.ValueString(),
		&k0rdent.GetClusterParams{IncludeStages: &includeStages}))
	if got == nil {
		addAPIError(&resp.Diagnostics, "read the cluster", httpResp, body, err)
		return
	}
	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	resp.Diagnostics.Append(data.fillObserved(*got)...)
	data.K8sVersion = boundKubernetesVersion(ctx, d.meta, target.region, data.ClusterType.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (data *clusterDataSourceModel) fillObserved(c cluster.Observation) diag.Diagnostics {
	var diags diag.Diagnostics
	data.UID = uidValue(c.Uid)
	data.ClusterType = stringOrNull(c.ClusterType)
	data.ClusterTypeName = stringOrNull(c.ClusterTypeName)
	data.DisplayName = stringOrNull(c.DisplayName)
	data.Description = stringOrNull(c.Description)
	data.SelfLink = stringOrNull(c.SelfLink)
	data.StateMessage = stringOrNull(c.StateMessage)
	data.NextAvailableClusterTypeVersion = stringOrNull(c.NextAvailableClusterTypeVersion)
	data.NodeCount = int64OrNull(c.NodeCount)

	data.State = enumOrNull(c.State)
	data.StateReason = enumOrNull(c.StateReason)
	data.UpgradeTargetVersionID = uidValue(c.TargetClusterTypeVersionId)
	data.Operation = operationFrom(c.Operation)

	if c.Health != nil {
		data.HealthState = enumOrNull(c.Health.State)
		data.HealthReason = stringOrNull(c.Health.Reason)
	}

	data.APIEndpoint = apiEndpointOf(c.ControlPlane)
	ca, caErr := clusterCACertificateOf(c.ControlPlane)
	if caErr != nil {
		diags.AddError("Invalid cluster CA certificate", caErr.Error())
	}
	data.ClusterCACertificate = ca
	if c.ControlPlane != nil {
		if h := c.ControlPlane.Hosted; h != nil {
			data.ControlPlaneState = enumOrNull(h.State)
			data.ControlPlaneMessage = stringOrNull(h.Message)
			data.ControlPlaneVersion = stringOrNull(h.Version)
			data.ControlPlaneDesired = int64OrNull(h.DesiredReplicas)
			data.ControlPlaneReadyCount = int64OrNull(h.ReadyReplicas)
		}
	}

	data.Tags = tagAnswerOfRequired(c.Tags).forDataSource()

	data.NodePools = make(map[string]clusterDataSourcePoolModel, len(c.NodePools))
	for _, p := range c.NodePools {
		data.NodePools[p.Id] = clusterDataSourcePoolModel{
			DisplayName:     stringOrNull(p.DisplayName),
			NodeCount:       types.Int64Value(p.NodeCount),
			TargetNodeCount: int64OrNull(p.TargetNodeCount),
		}
	}

	data.SecGroups = make([]types.String, 0, len(c.SecurityGroups))
	for _, g := range c.SecurityGroups {
		data.SecGroups = append(data.SecGroups, types.StringValue(g))
	}

	return diags
}

func apiEndpointDescription() string {
	return "URL of the Kubernetes API server. Null until the control plane has one. " +
		"`cluster_ca_certificate` carries the CA bundle when the platform reports one."
}

func clusterCACertificateDescription() string {
	return "PEM-encoded certificate bundle for the cluster's API server, ready for the " +
		"`cluster_ca_certificate` of the kubernetes and helm providers with no `base64decode`. " +
		"Only PEM CERTIFICATE blocks that parse as X.509 are kept. A nonempty bundle without one is an error. " +
		"Null while the endpoint is absent during early provisioning or the platform hasn't returned a bundle. " +
		"Hosted control plane clusters have no CA here. For those clusters, use the `cluster_ca_certificate` " +
		"output of the `" + ResourceName("cluster_kubeconfig") + "` ephemeral resource."
}

func apiEndpointOf(controlPlane *k0rdent.ClusterControlPlane) types.String {
	if controlPlane == nil || controlPlane.Endpoint == nil {
		return types.StringNull()
	}
	return stringOrNull(controlPlane.Endpoint.Url)
}

func clusterCACertificateOf(controlPlane *k0rdent.ClusterControlPlane) (types.String, error) {
	if controlPlane == nil || controlPlane.Endpoint == nil {
		return types.StringNull(), nil
	}
	return clusterCAValue(deref(controlPlane.Endpoint.CaCertificate))
}

func clusterCAValue(raw string) (types.String, error) {
	if raw == "" {
		return types.StringNull(), nil
	}
	var out bytes.Buffer
	for len(raw) > 0 {
		block, rest := pem.Decode([]byte(raw))
		if block == nil {
			break
		}
		raw = string(rest)
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			continue
		}
		out.Write(pem.EncodeToMemory(block))
	}
	if out.Len() == 0 {
		return types.StringNull(), errors.New("`cluster_ca_certificate` has no PEM CERTIFICATE blocks that parse as X.509")
	}
	return types.StringValue(out.String()), nil
}

var clusterHostedControlPlaneKey = privateKey[bool]{"hosted_control_plane", "the hosted control plane observation"}

func recordHostedControlPlane(ctx context.Context, private privateWriter, controlPlane *k0rdent.ClusterControlPlane) diag.Diagnostics {
	if controlPlane == nil || controlPlane.Hosted == nil {
		return nil
	}
	return clusterHostedControlPlaneKey.set(ctx, private, true)
}

func hasHostedControlPlane(ctx context.Context, private privateState) bool {
	hosted, _ := clusterHostedControlPlaneKey.get(ctx, private)
	return hosted
}

type hostedClusterCAPlanModifier struct{}

func (hostedClusterCAPlanModifier) Description(context.Context) string {
	return "Keeps the CA null after a hosted control plane has been observed."
}

func (m hostedClusterCAPlanModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (hostedClusterCAPlanModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || !req.PlanValue.IsUnknown() || !req.StateValue.IsNull() ||
		!hasHostedControlPlane(ctx, req.Private) {
		return
	}
	resp.PlanValue = types.StringNull()
}

func operationFrom(op *lifecycle.Operation) *clusterOperationModel {
	if op == nil {
		return nil
	}
	out := &clusterOperationModel{
		ExecutionID: stringOrNull(op.ExecutionId),
		Status:      enumOrNull(op.Status),
		Reason:      enumOrNull(op.Reason),
		Message:     stringOrNull(op.Message),
		StartedAt:   timeOrNull(op.StartedAt),
		CompletedAt: timeOrNull(op.CompletedAt),
	}
	if op.Progress != nil {
		out.PercentComplete = int64OrNull(op.Progress.PercentComplete)
		out.CurrentStage = stringOrNull(op.Progress.Current)
	}
	return out
}
