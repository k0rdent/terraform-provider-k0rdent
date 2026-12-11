// Package instancegroup contains the shared models for instance groups.
package instancegroup

import (
	"math"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

type instanceGroupFields k0rdent.InstanceGroup

// Group is an instance group with its node pools in this package's view.
type Group struct {
	instanceGroupFields

	// NodePools lists the pools. An empty list records a group with no pools.
	NodePools []NodePool `json:"nodePools,omitzero"`
}

// DesiredPoolSizes returns the last requested sizes by pool name. It returns
// nil when the response omitted its pools and an empty map for an empty list.
func (g Group) DesiredPoolSizes() map[string]int64 {
	if g.NodePools == nil {
		return nil
	}
	sizes := make(map[string]int64, len(g.NodePools))
	for _, pool := range g.NodePools {
		sizes[pool.NodePool] = pool.DesiredCount
	}
	return sizes
}

// PoolSizeMismatch records a pool whose desired and held host counts disagree.
type PoolSizeMismatch struct {
	Pool    string
	Desired int64
	Held    int64
}

// PoolSizeMismatches reports unequal desired and live counts in active groups.
func (g Group) PoolSizeMismatches() []PoolSizeMismatch {
	if g.State == nil || *g.State != k0rdent.InstanceGroupStateActive {
		return nil
	}
	var mismatches []PoolSizeMismatch
	for _, pool := range g.NodePools {
		held, observed := pool.HeldCount()
		if observed && held != pool.DesiredCount {
			mismatches = append(mismatches, PoolSizeMismatch{Pool: pool.NodePool, Desired: pool.DesiredCount, Held: held})
		}
	}
	return mismatches
}

type instanceGroupNodePoolFields k0rdent.NodePool

// NodePool is a pool's desired size with the live counts and started hosts the
// server reported.
type NodePool struct {
	instanceGroupNodePoolFields

	DesiredCount int64 `json:"desiredCount"`
	// HostsFired is the cumulative count started during the current operation.
	HostsFired *int64 `json:"hostsFired,omitempty"`
	// ReadyCount counts usable hosts. It is nil when the server has no live count.
	ReadyCount *int64 `json:"readyCount,omitempty"`
	// NotReadyCount counts other held hosts. It is nil when the server has no live count.
	NotReadyCount *int64            `json:"notReadyCount,omitempty"`
	InstanceRefs  []PoolInstanceRef `json:"instanceRefs,omitzero"`
	Instances     *PoolInstances    `json:"instances,omitempty"`
}

// HeldCount reports the sum when both live counts are present and valid.
func (p NodePool) HeldCount() (int64, bool) {
	if p.ReadyCount == nil || p.NotReadyCount == nil {
		return 0, false
	}
	ready, notReady := *p.ReadyCount, *p.NotReadyCount
	if ready < 0 || notReady < 0 || ready > math.MaxInt64-notReady {
		return 0, false
	}
	return ready + notReady, true
}

// PoolInstanceRef identifies one host in a pool.
type PoolInstanceRef struct {
	ID         string `json:"id"`
	ServerSlug string `json:"serverSlug"`
}

// PoolInstances is a page of host observations for one pool.
type PoolInstances struct {
	Instances []instance.Observation `json:"instances,omitzero"`
	// NextPageToken continues the listing using the pool's ID and the original deletion filter.
	NextPageToken *string `json:"nextPageToken,omitempty"`
}

type instanceGroupPageFields k0rdent.InstanceGroupPage

// Page is one page of instance groups.
type Page struct {
	instanceGroupPageFields

	InstanceGroups []Group `json:"instanceGroups"`
}
