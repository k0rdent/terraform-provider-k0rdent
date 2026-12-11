package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type instanceGroupCreateFields k0rdent.InstanceGroupCreateRequest

// InstanceGroupCreateRequest selects a cluster type and the node pools for a new group. A nil pool size uses the cluster type's default.
type InstanceGroupCreateRequest struct {
	instanceGroupCreateFields

	NodePools []InstanceGroupNodePoolCreateRequest `json:"nodePools"`
}

// NewInstanceGroupCreateRequest starts a create request for clusterType. Add node pools before sending it.
func NewInstanceGroupCreateRequest(clusterType string) InstanceGroupCreateRequest {
	return InstanceGroupCreateRequest{instanceGroupCreateFields: instanceGroupCreateFields{ClusterType: clusterType}}
}

// InstanceGroupNodePoolCreateRequest identifies a pool to create. Size sets its absolute host count, or nil selects the pool's default.
type InstanceGroupNodePoolCreateRequest struct {
	NodePool string `json:"nodePool"`
	Size     *int64 `json:"size,omitempty"`
}

// InstanceGroupUpdateRequest changes the group's display name or labels without changing its pool sizes.
type InstanceGroupUpdateRequest = k0rdent.InstanceGroupUpdateRequest

// InstanceGroupPoolTarget sets an absolute size for one node pool during a scale up or correction.
type InstanceGroupPoolTarget instancegroup.PoolTarget

// InstanceGroupScaleRequest holds either pool size targets or instance IDs to remove. The two scale modes can't be combined.
type InstanceGroupScaleRequest struct {
	fields instanceGroupScaleFields
}

type instanceGroupScaleWireFields k0rdent.InstanceGroupScaleRequest

type instanceGroupScaleFields struct {
	instanceGroupScaleWireFields
	NodePools []InstanceGroupPoolTarget `json:"nodePools,omitempty"`
}

// NewInstanceGroupScaleUp sets absolute pool sizes for growth or correction.
// Supply at least one pool target.
func NewInstanceGroupScaleUp(pools ...InstanceGroupPoolTarget) InstanceGroupScaleRequest {
	return InstanceGroupScaleRequest{fields: instanceGroupScaleFields{NodePools: pools}}
}

// NewInstanceGroupScaleDown identifies the exact instances to remove.
// Supply at least one instance ID.
func NewInstanceGroupScaleDown(instanceIDs ...string) InstanceGroupScaleRequest {
	return InstanceGroupScaleRequest{fields: instanceGroupScaleFields{
		instanceGroupScaleWireFields: instanceGroupScaleWireFields{InstancesToDelete: &instanceIDs},
	}}
}

// MarshalJSON encodes one scale mode and rejects a request with both modes or neither mode.
func (r InstanceGroupScaleRequest) MarshalJSON() ([]byte, error) {
	hasPoolTargets := len(r.fields.NodePools) != 0
	hasInstanceIDs := r.fields.InstancesToDelete != nil && len(*r.fields.InstancesToDelete) != 0
	if hasPoolTargets == hasInstanceIDs {
		return nil, errors.New("instance group scale requires pool targets or instance IDs")
	}
	return json.Marshal(r.fields)
}

// InstanceGroup is the observed group identity, lifecycle state, and node pools.
type InstanceGroup = instancegroup.Group

// InstanceGroupNodePool describes a pool's desired and observed sizes. Nil observed counts mean the API couldn't report them.
type InstanceGroupNodePool = instancegroup.NodePool

// InstanceGroupPoolInstanceRef identifies an instance assigned to a node pool.
type InstanceGroupPoolInstanceRef = instancegroup.PoolInstanceRef

// InstanceGroupPoolInstances lists the instances observed in one node pool.
type InstanceGroupPoolInstances = instancegroup.PoolInstances

// InstanceGroupPage contains one page of groups and the service's pagination metadata.
type InstanceGroupPage = instancegroup.Page

// WaitForInstanceGroup polls until the group is active. It returns the last observed group when failure, deletion, or the context ends the wait.
func (c *Client) WaitForInstanceGroup(ctx context.Context, region, project, id string, interval time.Duration) (InstanceGroup, error) {
	return waitForResource(ctx, id, interval, false, "deleted", func(attempt context.Context) (InstanceGroup, string, error) {
		group, err := c.GetInstanceGroup(attempt, region, project, id, nil)
		return group, stateValue(group.State), err
	})
}

// WaitForInstanceGroupDeletion waits until the service stops serving the group.
// Canceling an in-flight create can briefly leave the group in a failed state.
func (c *Client) WaitForInstanceGroupDeletion(ctx context.Context, region, project, id string, interval time.Duration) error {
	var phase k0rdent.InstanceGroupState
	opts := behavior.WaitOptions{Interval: interval, Deleting: true}
	_, err := behavior.Wait(ctx, id, opts, func(attempt context.Context) (InstanceGroup, string, error) {
		group, err := c.GetInstanceGroup(attempt, region, project, id, nil)
		state := stateValue(group.State)
		switch current := k0rdent.InstanceGroupState(state); current {
		case k0rdent.InstanceGroupStateCreating, k0rdent.InstanceGroupStateActive,
			k0rdent.InstanceGroupStateUpdating, k0rdent.InstanceGroupStateDeleting:
			phase = current
		case k0rdent.InstanceGroupStateFailed:
			if phase == "" && stateValue(group.StateReason) == string(k0rdent.StateReasonCANCELLED) {
				phase = k0rdent.InstanceGroupStateCreating
			}
			if phase != k0rdent.InstanceGroupStateCreating {
				return group, state, errors.New("instance group teardown failed")
			}
		}
		return group, state, err
	})
	return err
}
