package cluster

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

type wireScaleTarget = struct {
	Id        string `json:"id"` //nolint:revive,staticcheck // Match the generated request's pool field.
	NodeCount int    `json:"nodeCount"`
}

// WireScaleRequests builds the generated scale request bodies for the pools that
// grow and the pools that shrink.
// The API refuses a request that mixes increases with decreases.
func WireScaleRequests(desired, settled map[string]int) (increases, decreases k0rdent.ClusterScaleRequest) {
	up, down := SplitScaleTargets(desired, settled, func(id string, count int) wireScaleTarget {
		return wireScaleTarget{Id: id, NodeCount: count}
	})
	return k0rdent.ClusterScaleRequest{NodePools: up}, k0rdent.ClusterScaleRequest{NodePools: down}
}
