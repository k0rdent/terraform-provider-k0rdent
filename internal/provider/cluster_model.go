package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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

func snapshotOfCluster(c k0rdent.Cluster) clusterNow {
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

const failedState = string(k0rdent.ClusterStateFailed)

func (f failedRead) waits() bool {
	return f.Reason != string(k0rdent.StateReasonCANCELLED)
}

func clusterPoolsFromModel(ctx context.Context, m types.Map) (map[string]int, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := map[string]int{}
	if m.IsNull() || m.IsUnknown() {
		return out, diags
	}
	var pools map[string]clusterNodePoolModel
	diags.Append(m.ElementsAs(ctx, &pools, false)...)
	for id, p := range pools {
		if p.NodeCount.IsNull() || p.NodeCount.IsUnknown() {
			continue
		}
		out[id] = int(p.NodeCount.ValueInt64())
	}
	return out, diags
}

func executionOf(c *k0rdent.Cluster) string {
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
