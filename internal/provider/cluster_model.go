package provider

import (
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type clusterResource struct {
	meta *Meta
}

// clusterModel is the Terraform state shape, not an API type. Nothing here is
// serialised to the platform: every request and response body comes from the
// generated types, so a hand-written struct cannot drift from the contract.
type clusterModel struct {
	// OnDestroyBusy is what a destroy does with a cluster mid-operation. It is
	// never sent to the platform: see cluster_destroy_busy.go.
	OnDestroyBusy types.String `tfsdk:"on_destroy_busy"`
	// OnFailed is what a plan does with a cluster read `failed`. It is never
	// sent to the platform: see cluster_failed.go.
	OnFailed types.String `tfsdk:"on_failed"`
	// OnCreateTimeout is what a create wait does at its deadline.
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

	// uid is the platform's uid for the cluster read, which own_object.go
	// keeps in private state. UID is the same value as an attribute.
	uid string
	// failed is what the platform said about a cluster read `failed`, which
	// cluster_failed.go keeps in private state. Not an attribute: it moves
	// without a write.
	failed failedRead
	// createToken is the token the platform's tag held at this read, for
	// cluster_token_tag.go. Never an attribute: it stays out of state.
	createToken string
}

// failedRead is what the platform said about a cluster read `failed`.
type failedRead struct {
	// Reason is `stateReason`, and Detail it with `stateMessage` as
	// stateDetail words them.
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

type clusterNow struct {
	found bool
	state k0rdent.ClusterState
	// execution is `operation.executionId`, the id a cancel has to name.
	execution string
	// status is `operation.status`, which reads `cancelled` once a cancel
	// has settled the cluster.
	status      k0rdent.OperationStatus
	completed   time.Time
	uid, reason string
	// another is the uid of a cluster under the id that isn't the row's,
	// which a destroy reads as its own being gone.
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
