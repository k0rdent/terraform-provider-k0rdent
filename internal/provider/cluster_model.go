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
	meta *Meta
	scopedResource[clusterModel, k0rdent.Cluster]
}

type clusterModel struct {
	OnDestroyBusy   types.String `tfsdk:"on_destroy_busy"`
	OnFailed        types.String `tfsdk:"on_failed"`
	OnCreateTimeout types.String `tfsdk:"on_create_timeout"`

	ID                  types.String   `tfsdk:"id"`
	UID                 types.String   `tfsdk:"uid"`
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
	AdoptOnly           types.Bool     `tfsdk:"adopt_only"`
	Timeouts            timeouts.Value `tfsdk:"timeouts"`
	AllowReplace        types.Bool     `tfsdk:"allow_replace"`

	uid         string
	failed      failedRead
	createToken string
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
	completed   time.Time
	uid, reason string
	// another is the uid of a different cluster now under this id.
	another string
}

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
		if op.CompletedAt != nil {
			out.completed = *op.CompletedAt
		}
	}
	return out
}

var clusterResumeMetadata = []string{nameDisplayName, nameDescription, "tags"}

func (m clusterModel) scoped() scopedFields {
	return scopedFields{
		region: m.Region, project: m.Project, id: m.ID.ValueString(), uid: m.uid,
		state: m.State, timeouts: m.Timeouts,
	}
}

func (f failedRead) waits() bool {
	return f.Reason != string(k0rdent.StateReasonCANCELLED)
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

type clusterNodePoolModel struct {
	NodeCount types.Int64 `tfsdk:"node_count"`
}

func clusterNodePoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameNodeCount: types.Int64Type,
	}}
}

func (m clusterModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
		Tags:        m.Tags,
		TagsAll:     m.TagsAll,
	}
}
