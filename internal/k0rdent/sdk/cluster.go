package sdk

import (
	"context"
	"errors"
	"math"

	"github.com/oapi-codegen/nullable"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func clusterTypeOffsets(query *k0rdent.ListClusterTypesParams) error {
	const operation = "listClusterTypes"
	if query.PageToken == nil && query.PageSize == nil {
		return nil
	}
	if cursorValue(query.PageToken) != "" {
		return k0rdent.NewRequestError(operation, errors.New("cluster type lists do not support continuation tokens"))
	}
	if query.Offset != nil || query.Limit != nil || query.IncludeTotal != nil {
		return k0rdent.NewRequestError(operation, errors.New("cluster type paging options mix cursor and offset parameters"))
	}
	if query.PageSize != nil {
		size := *query.PageSize
		if size < 0 || size > math.MaxInt32 {
			return k0rdent.NewRequestError(operation, errors.New("cluster type page size is outside the supported range"))
		}
		if size > 0 {
			query.Limit = new(int32(size))
		}
	}
	query.PageToken, query.PageSize = nil, nil
	return nil
}

type clusterCreateFields k0rdent.ClusterCreateRequest

// ClusterCreateRequest is the body for creating a cluster. Node pools are sent
// in the order given and left out when the slice is empty.
type ClusterCreateRequest struct {
	clusterCreateFields

	// AuditPolicy selects a named policy. Omission and null select the default.
	// Sending an empty string opts out of audit logging where permitted.
	AuditPolicy nullable.Nullable[string] `json:"auditPolicy,omitempty"`

	NodePools []ClusterNodePoolCreateRequest `json:"nodePools,omitzero"`
}

// NewClusterCreateRequest returns a create body for one cluster type. The
// caller sets the remaining fields before sending it.
func NewClusterCreateRequest(clusterType string) ClusterCreateRequest {
	return ClusterCreateRequest{clusterCreateFields: clusterCreateFields{ClusterType: clusterType}}
}

// NewNamedClusterCreateRequest returns a create body with a caller chosen ID,
// which lets the caller reconcile the write after an unreadable reply.
func NewNamedClusterCreateRequest(id, clusterType string) ClusterCreateRequest {
	request := NewClusterCreateRequest(clusterType)
	request.Id = &id
	return request
}

// ClusterNodePoolCreateRequest asks for one node pool on a new cluster. A nil
// NodeCount leaves the size to the server.
type ClusterNodePoolCreateRequest struct {
	ID        string `json:"id"`
	NodeCount *int64 `json:"nodeCount,omitempty"`
}

// ClusterUpdateRequest is the body for patching a cluster.
type ClusterUpdateRequest = k0rdent.ClusterUpdateRequest

type clusterScaleFields k0rdent.ClusterScaleRequest

// ClusterScaleRequest scales the node pools of a cluster. The API accepts only
// one direction per request, so use SplitClusterScaleRequests to build the two.
type ClusterScaleRequest struct {
	clusterScaleFields

	NodePools []ClusterNodePoolScaleTarget `json:"nodePools"`
}

// ClusterNodePoolScaleTarget names one node pool and the absolute node count it
// should reach.
type ClusterNodePoolScaleTarget struct {
	ID        string `json:"id"`
	NodeCount int64  `json:"nodeCount"`
}

// SplitClusterScaleRequests compares desired and settled pool sizes. It returns
// the pools that grow or are new and the pools that shrink, in pool ID order,
// leaving unchanged pools out of both.
func SplitClusterScaleRequests(desired, settled map[string]int64) (increases, decreases ClusterScaleRequest) {
	up, down := cluster.SplitScaleTargets(desired, settled, func(id string, count int64) ClusterNodePoolScaleTarget {
		return ClusterNodePoolScaleTarget{ID: id, NodeCount: count}
	})
	return ClusterScaleRequest{NodePools: up}, ClusterScaleRequest{NodePools: down}
}

// Cluster is one cluster as the shared cluster package reports it, including
// its node pools and any in-flight operation.
type Cluster = cluster.Observation

// ClusterNodePool is one node pool of a cluster with its settled size and, during
// a scale, its target size and progress.
type ClusterNodePool = cluster.Pool

// ClusterPoolInstances is the first page of instance details reported for a
// node pool.
type ClusterPoolInstances = cluster.PoolInstances

// ClusterNodePoolProgress reports the ready node count of a node pool and its
// servers by lifecycle state.
type ClusterNodePoolProgress = cluster.NodePoolProgress

// ClusterPoolServerCounts counts the servers of a node pool by lifecycle state.
type ClusterPoolServerCounts = cluster.PoolServerCounts

// ClusterPage is one page of clusters with its paging metadata.
type ClusterPage = cluster.Page

// ListClusterSSHAccess returns the users allowed to reach a cluster over SSH, as
// the platform reports them.
func (c *Client) ListClusterSSHAccess(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) ([]k0rdent.SshUser, error) {
	reader := cluster.SSHAccessReader{Wire: c.wire, Policy: c.policy}
	return reader.ListClusterSshAccess(ctx, region, project, id, edits...)
}
