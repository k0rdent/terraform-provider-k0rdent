package cluster

// SettledSizes holds the settled node count of each pool by pool ID and the
// cluster total.
type SettledSizes struct {
	ByID  map[string]int64
	Total int64
}

// SettledSizes collects the settled pool sizes of a cluster, keyed by pool ID.
// The cluster's own node count replaces the pool sum when the server reports it.
func (c Observation) SettledSizes() SettledSizes {
	sizes := SettledSizes{ByID: make(map[string]int64, len(c.NodePools))}
	for _, pool := range c.NodePools {
		sizes.ByID[pool.Id] = pool.NodeCount
		sizes.Total += pool.NodeCount
	}
	if c.NodeCount != nil {
		sizes.Total = *c.NodeCount
	}
	return sizes
}
