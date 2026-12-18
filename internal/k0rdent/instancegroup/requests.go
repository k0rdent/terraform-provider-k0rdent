package instancegroup

import (
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// PoolTarget names a pool and the host count to request for it.
type PoolTarget struct {
	NodePool string `json:"nodePool"`
	Size     int64  `json:"size"`
}

// PoolSizeError reports a requested pool size outside the range the API accepts.
type PoolSizeError struct {
	Pool string
	Size int64
}

// Error names the pool, the requested size, and the accepted range.
func (e *PoolSizeError) Error() string {
	return fmt.Sprintf("Pool %q requests %d hosts. Use a size from 0 to %d.", e.Pool, e.Size, math.MaxInt32)
}

// PoolTargets holds validated per-pool counts sorted by pool name.
type PoolTargets struct {
	targets []scalePool
}

// NewPoolTargets validates count bounds and sorts the targets by pool name.
func NewPoolTargets(counts map[string]int64) (PoolTargets, *PoolSizeError) {
	targets := make([]scalePool, 0, len(counts))
	for _, pool := range slices.Sorted(maps.Keys(counts)) {
		size := counts[pool]
		if size < 0 || size > math.MaxInt32 {
			return PoolTargets{}, &PoolSizeError{Pool: pool, Size: size}
		}
		targets = append(targets, scalePool{NodePool: pool, Size: int32(size)})
	}
	return PoolTargets{targets: targets}, nil
}

// Len reports how many pools the targets cover.
func (p PoolTargets) Len() int { return len(p.targets) }

// CreatePool is one pool entry in a create request, with its size always set.
type CreatePool = struct {
	NodePool string `json:"nodePool"`
	Size     *int32 `json:"size,omitempty"`
}

// CreatePools produces create entries that set each size explicitly, including zero.
func (p PoolTargets) CreatePools() []CreatePool {
	pools := make([]CreatePool, len(p.targets))
	for i, target := range p.targets {
		pools[i] = CreatePool{NodePool: target.NodePool, Size: new(target.Size)}
	}
	return pools
}

type scalePool = struct {
	NodePool string `json:"nodePool"`
	Size     int32  `json:"size"`
}

// ScaleUpRequest copies the validated targets into the request the scale
// endpoint accepts.
func (p PoolTargets) ScaleUpRequest() k0rdent.InstanceGroupScaleRequest {
	pools := slices.Clone(p.targets)
	return k0rdent.InstanceGroupScaleRequest{NodePools: &pools}
}
