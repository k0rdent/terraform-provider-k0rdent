package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterResource struct {
	resourceConfig
	scopedResource[clusterModel, k0rdent.Cluster]
}

type clusterModel struct {
	OnDestroyBusy   types.String `tfsdk:"on_destroy_busy"`
	OnFailed        types.String `tfsdk:"on_failed"`
	OnCreateTimeout types.String `tfsdk:"on_create_timeout"`

	OwnedCreateTokenDigest ownershipDigestValue `tfsdk:"owned_create_token_digest"`

	ID                  types.String   `tfsdk:"id"`
	UID                 types.String   `tfsdk:"uid"`
	CreateTokenDigest   types.String   `tfsdk:"create_token_digest"`
	TakeoverShrink      types.String   `tfsdk:"takeover_shrink"`
	DoubtfulCreate      types.String   `tfsdk:"doubtful_create"`
	Region              types.String   `tfsdk:"region"`
	Project             types.String   `tfsdk:"project"`
	ClusterType         types.String   `tfsdk:"cluster_type"`
	ClusterTypeResolved types.String   `tfsdk:"cluster_type_resolved"`
	KubernetesVersion   types.String   `tfsdk:"kubernetes_version"`
	DisplayName         types.String   `tfsdk:"display_name"`
	Description         types.String   `tfsdk:"description"`
	Tags                types.Map      `tfsdk:"tags"`
	TagsAll             types.Map      `tfsdk:"tags_all"`
	NodePool            types.Map      `tfsdk:"node_pool"`
	NodeCount           types.Int64    `tfsdk:"node_count"`
	State               types.String   `tfsdk:"state"`
	SelfLink            types.String   `tfsdk:"self_link"`
	APIEndpoint         types.String   `tfsdk:"api_endpoint"`
	VPC                 types.String   `tfsdk:"vpc"`
	SecurityGroups      types.List     `tfsdk:"security_groups"`
	StorageCeilingGiB   types.Int64    `tfsdk:"storage_ceiling_gib"`
	SSHAccess           types.Set      `tfsdk:"ssh_access"`
	SSHPublicKeysWO     types.Map      `tfsdk:"ssh_public_keys_wo"`
	CreateToken         types.String   `tfsdk:"create_token"`
	AdoptUID            types.String   `tfsdk:"adopt_uid"`
	AdoptOnly           types.Bool     `tfsdk:"adopt_only"`
	Timeouts            timeouts.Value `tfsdk:"timeouts"`
	AllowReplace        types.Bool     `tfsdk:"allow_replace"`

	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`

	uid, createToken string
	failed           failedRead
}

type failedRead struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

type clusterNow struct {
	found       bool
	state       k0rdent.ClusterState
	execution   string
	status      k0rdent.OperationStatus
	started     time.Time
	completed   time.Time
	uid, reason string
	// another is the uid of a different cluster now under this id.
	another string
}

// endedFailed reports a failed cluster whose last operation failed or was
// cancelled, and when.
func (now clusterNow) endedFailed() bool {
	ended := now.status == k0rdent.OperationStatusFailed || now.cancelled()
	return now.state == k0rdent.ClusterStateFailed && ended && now.execution != "" && !now.completed.IsZero()
}

func (now clusterNow) cancelled() bool { return now.status == k0rdent.OperationStatusCancelled }

func snapshotOfCluster(c cluster.Observation) clusterNow {
	out := clusterNow{found: true, uid: uidOf(c.Uid), reason: reasonString(c.StateReason)}
	if c.State != nil {
		out.state = *c.State
	}
	if op := c.Operation; op != nil {
		if op.ExecutionId != nil {
			out.execution = *op.ExecutionId
		}
		if op.Status != nil {
			out.status = *op.Status
		}
		if op.StartedAt != nil {
			out.started = *op.StartedAt
		}
		if op.CompletedAt != nil {
			out.completed = *op.CompletedAt
		}
	}
	return out
}

func (m clusterModel) scoped() scopedFields {
	return scopedFields{
		region: m.Region, project: m.Project, id: m.ID.ValueString(), uid: m.uid,
		state: m.State, timeouts: m.Timeouts,
	}
}

func (f failedRead) waits() bool {
	return !cluster.IsFinalFailure(k0rdent.StateReason(f.Reason))
}

func clusterPoolsFromModel(ctx context.Context, m types.Map) (map[string]int, diag.Diagnostics) {
	counts, diags := clusterPoolSizes(ctx, m)
	out := make(map[string]int, len(counts))
	for id, count := range counts {
		n, ok := clusterPoolSizeForWrite(id, count, &diags)
		if ok {
			out[id] = n
		}
	}
	return out, diags
}

func clusterPoolSizes(ctx context.Context, m types.Map) (map[string]int64, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := map[string]int64{}
	if m.IsNull() || m.IsUnknown() {
		return out, diags
	}
	var pools map[string]clusterNodePoolModel
	diags.Append(m.ElementsAs(ctx, &pools, false)...)
	for id, p := range pools {
		if p.NodeCount.IsNull() || p.NodeCount.IsUnknown() {
			continue
		}
		out[id] = p.NodeCount.ValueInt64()
	}
	return out, diags
}

func clusterPoolSizeForWrite(id string, count int64, diags *diag.Diagnostics) (int, bool) {
	n := int(count)
	if int64(n) != count {
		diags.AddError("The cluster pool count exceeds the write client's range", fmt.Sprintf("Pool %q has a node count of %d.", id, count))
		return 0, false
	}
	return n, true
}

func executionOf(c *cluster.Observation) string {
	if c.Operation == nil || c.Operation.ExecutionId == nil {
		return ""
	}
	return *c.Operation.ExecutionId
}

const (
	nameLabels          = "labels"
	nameTaints          = "taints"
	nameEffectiveTaints = "effective_taints"
	nameTaintKey        = "key"
	nameTaintValue      = "value"
	nameTaintEffect     = "effect"
)

type clusterNodePoolModel struct {
	NodeCount       types.Int64 `tfsdk:"node_count"`
	Labels          types.Map   `tfsdk:"labels"`
	Taints          types.List  `tfsdk:"taints"`
	EffectiveTaints types.List  `tfsdk:"effective_taints"`
}

type nodeTaintModel struct {
	Key    types.String `tfsdk:"key"`
	Value  types.String `tfsdk:"value"`
	Effect types.String `tfsdk:"effect"`
}

func nodeTaintObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameTaintKey:    types.StringType,
		nameTaintValue:  types.StringType,
		nameTaintEffect: types.StringType,
	}}
}

func clusterNodePoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameNodeCount:       types.Int64Type,
		nameLabels:          types.MapType{ElemType: types.StringType},
		nameTaints:          types.ListType{ElemType: nodeTaintObjectType()},
		nameEffectiveTaints: types.ListType{ElemType: nodeTaintObjectType()},
	}}
}

func nodeLabelsFromAPI(labels *k0rdent.NodeLabels) map[string]string {
	if labels == nil || len(*labels) == 0 {
		return nil
	}
	return map[string]string(*labels)
}

// nodeTaintsFromAPI reads taints as the platform reports them. An empty value
// is the same taint as one with none, so both read as null.
func nodeTaintsFromAPI(taints *[]k0rdent.NodeTaint) []nodeTaintModel {
	if taints == nil || len(*taints) == 0 {
		return nil
	}
	out := make([]nodeTaintModel, 0, len(*taints))
	for _, taint := range *taints {
		out = append(out, nodeTaintModel{
			Key:    types.StringValue(taint.Key),
			Value:  textOrNull(taint.Value),
			Effect: types.StringValue(string(taint.Effect)),
		})
	}
	return out
}

func clusterNodePoolFromAPI(ctx context.Context, pool cluster.Pool) (clusterNodePoolModel, diag.Diagnostics) {
	out := clusterNodePoolModel{
		NodeCount:       types.Int64Value(pool.NodeCount),
		Labels:          types.MapNull(types.StringType),
		Taints:          types.ListNull(nodeTaintObjectType()),
		EffectiveTaints: types.ListNull(nodeTaintObjectType()),
	}
	var diags diag.Diagnostics
	if labels := nodeLabelsFromAPI(pool.Labels); labels != nil {
		var d diag.Diagnostics
		out.Labels, d = types.MapValueFrom(ctx, types.StringType, labels)
		diags.Append(d...)
	}
	if taints := nodeTaintsFromAPI(pool.Taints); taints != nil {
		var d diag.Diagnostics
		out.EffectiveTaints, d = types.ListValueFrom(ctx, nodeTaintObjectType(), taints)
		diags.Append(d...)
	}
	return out, diags
}

func (m clusterModel) metadata() tenantMetadata {
	return taggedMetadata(m.DisplayName, m.Description, m.Tags, m.TagsAll)
}

func boundRef(m clusterModel) string {
	if v := m.ClusterTypeResolved.ValueString(); v != "" {
		return v
	}
	return m.ClusterType.ValueString()
}

// freedAmounts is the quota the cluster gives back once it's gone.
func (m clusterModel) freedAmounts(ctx context.Context) map[string]int64 {
	var pools map[string]clusterNodePoolModel
	m.NodePool.ElementsAs(ctx, &pools, false)
	var nodes int64
	for _, p := range pools {
		nodes += p.NodeCount.ValueInt64()
	}
	return map[string]int64{quotaNodes: nodes, quotaStorage: m.StorageCeilingGiB.ValueInt64()}
}
