package cluster_test

import (
	"maps"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func TestSettledPoolSizesUsesTheReportedTotalWhenPresent(t *testing.T) {
	pools := []k0rdent.ClusterNodePool{
		{Id: "workers", NodeCount: 2, TargetNodeCount: new(4)},
		{Id: "control-plane", NodeCount: 1},
	}
	for _, test := range []struct {
		name     string
		reported *int
		total    int64
	}{
		{"omitted", nil, 3},
		{"zero", new(0), 0},
		{"higher than pool sum", new(5), 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := cluster.SettledPoolSizes(k0rdent.Cluster{NodePools: pools, NodeCount: test.reported})
			if got.Total != test.total || !maps.Equal(got.ByID, map[string]int{"workers": 2, "control-plane": 1}) {
				t.Fatalf("pool sizes = %+v, want settled sizes and total %d", got, test.total)
			}
		})
	}
}
