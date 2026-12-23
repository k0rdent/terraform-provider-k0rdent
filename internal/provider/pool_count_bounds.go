package provider

import (
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

type versionBounds struct {
	number int32
	pools  map[string]k0rdent.ClusterTypeNodePool
}

func newVersionBounds(number int32, nodes []template.ClusterTypeNodePool) versionBounds {
	if nodes == nil {
		return versionBounds{number: number}
	}
	pools := make(map[string]k0rdent.ClusterTypeNodePool, len(nodes))
	for _, node := range nodes {
		pools[node.Id] = k0rdent.ClusterTypeNodePool{NodeCountMin: node.NodeCountMin, NodeCountMax: node.NodeCountMax}
	}
	return versionBounds{number: number, pools: pools}
}

func poolCountFits(p k0rdent.ClusterTypeNodePool, count int64) bool {
	return (p.NodeCountMin == nil || count >= int64(*p.NodeCountMin)) &&
		(p.NodeCountMax == nil || count <= int64(*p.NodeCountMax))
}

func poolCountRange(p k0rdent.ClusterTypeNodePool) string {
	lo := int32(0)
	if p.NodeCountMin != nil {
		lo = *p.NodeCountMin
	}
	if p.NodeCountMax == nil {
		return fmt.Sprintf("at least %d", lo)
	}
	return fmt.Sprintf("%d to %d", lo, *p.NodeCountMax)
}
