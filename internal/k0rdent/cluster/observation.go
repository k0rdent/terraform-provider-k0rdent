package cluster

import (
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

type clusterFields k0rdent.Cluster

// Observation is a cluster as the provider reads it, with node counts widened
// to int64 and the operation decoded into a provider type.
type Observation struct {
	clusterFields

	// NodeCount is the total across all pools. It is nil when the server omits it.
	NodeCount *int64 `json:"nodeCount,omitempty"`

	NodePools []Pool `json:"nodePools"`

	Operation *lifecycle.Operation `json:"operation,omitempty"`
}

// LifecycleState returns the cluster state, or an empty state when the server
// omitted it.
func LifecycleState(c Observation) k0rdent.ClusterState {
	if c.State == nil {
		return ""
	}
	return *c.State
}

// IsFinalFailure reports whether a failed cluster's reason precludes recovery.
func IsFinalFailure(reason k0rdent.StateReason) bool {
	return reason == k0rdent.StateReasonCANCELLED
}

// HasFinalFailure reports whether the observation carries a final failure reason.
func (c Observation) HasFinalFailure() bool {
	return c.StateReason != nil && IsFinalFailure(*c.StateReason)
}

// FailedAt returns the completion time of a failed operation, if reported.
func (c Observation) FailedAt() time.Time {
	op := c.Operation
	if op != nil && op.Status != nil && *op.Status == k0rdent.OperationStatusFailed && op.CompletedAt != nil {
		return *op.CompletedAt
	}
	return time.Time{}
}

type clusterNodePoolFields k0rdent.ClusterNodePool

// Pool is a cluster node pool carrying its settled size, the target size during
// a scale, and its progress and instance details when reported.
type Pool struct {
	clusterNodePoolFields

	// NodeCount is the settled size of the pool.
	NodeCount int64 `json:"nodeCount"`

	// TargetNodeCount is the requested size during a scale operation. It is nil when omitted.
	TargetNodeCount *int64 `json:"targetNodeCount,omitempty"`

	Progress *NodePoolProgress `json:"progress,omitempty"`

	// Instances is the first page of instance details when the service includes it.
	Instances *PoolInstances `json:"instances,omitempty"`
}

// PoolInstances is the first page of instance details reported for a pool.
type PoolInstances struct {
	// Instances contains the returned host details, including an empty slice for an empty pool.
	Instances *[]instance.Observation `json:"instances,omitempty"`

	NextPageToken *string `json:"nextPageToken,omitempty"`
}

// NodePoolProgress reports the ready node count of a pool and its servers by
// lifecycle state.
type NodePoolProgress struct {
	// NodesReady counts servers with a Ready Kubernetes node.
	NodesReady *int64 `json:"nodesReady,omitempty"`

	Servers *PoolServerCounts `json:"servers,omitempty"`
}

// PoolServerCounts counts each reserved server in Total and at most one
// lifecycle state.
type PoolServerCounts struct {
	Acquiring      int64 `json:"acquiring"`
	Deprovisioning int64 `json:"deprovisioning"`
	Failed         int64 `json:"failed"`
	Provisioned    int64 `json:"provisioned"`
	Provisioning   int64 `json:"provisioning"`
	Releasing      int64 `json:"releasing"`
	Total          int64 `json:"total"`
}

type clusterPageFields k0rdent.ClusterPage

// Page is one page of cluster observations with its paging metadata.
type Page struct {
	clusterPageFields

	Clusters []Observation `json:"clusters"`
}
