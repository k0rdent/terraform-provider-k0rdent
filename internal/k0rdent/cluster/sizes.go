package cluster

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

// PoolSizes holds the settled node count of each pool by pool ID and the
// cluster total as a widened count.
type PoolSizes struct {
	ByID  map[string]int
	Total int64
}

// SettledPoolSizes collects the settled pool sizes of a wire cluster, keyed by
// pool ID. The cluster node count replaces the pool sum when it is present.
func SettledPoolSizes(cluster k0rdent.Cluster) PoolSizes {
	sizes := PoolSizes{ByID: make(map[string]int, len(cluster.NodePools))}
	for _, pool := range cluster.NodePools {
		sizes.ByID[pool.Id] = pool.NodeCount
		sizes.Total += int64(pool.NodeCount)
	}
	if cluster.NodeCount != nil {
		sizes.Total = int64(*cluster.NodeCount)
	}
	return sizes
}
