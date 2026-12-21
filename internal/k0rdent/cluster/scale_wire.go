package cluster

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

// WireScaleRequests builds the generated scale request bodies for the pools that
// grow and the pools that shrink.
// The API refuses a request that mixes increases with decreases.
func WireScaleRequests(desired, settled map[string]int) (increases, decreases k0rdent.ClusterScaleRequest) {
	up, down := SplitScaleTargets(desired, settled, func(id string, count int) k0rdent.ClusterNodePoolScaleRequest {
		return k0rdent.ClusterNodePoolScaleRequest{Id: id, NodeCount: count}
	})
	return k0rdent.ClusterScaleRequest{NodePools: up}, k0rdent.ClusterScaleRequest{NodePools: down}
}
