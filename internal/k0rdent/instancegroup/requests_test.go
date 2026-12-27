package instancegroup_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func TestPoolTargetsSupplyExplicitSizesInStableOrder(t *testing.T) {
	targets, invalid := instancegroup.NewPoolTargets(map[string]int64{"workers": math.MaxInt32, "idle": 0})
	if invalid != nil || targets.Len() != 2 {
		t.Fatalf("got %d targets and error %v", targets.Len(), invalid)
	}
	for _, tc := range []struct {
		name string
		body any
		want string
	}{
		{"create", k0rdent.InstanceGroupCreateRequest{ClusterType: "example", NodePools: targets.CreatePools()},
			`{"clusterType":"example","nodePools":[{"nodePool":"idle","size":0},{"nodePool":"workers","size":2147483647}]}`},
		{"scale", targets.ScaleUpRequest(), `{"nodePools":[{"nodePool":"idle","size":0},{"nodePool":"workers","size":2147483647}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.body)
			if err != nil || string(got) != tc.want {
				t.Fatalf("body = %s, error = %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestPoolTargetsRejectUnrepresentableSizes(t *testing.T) {
	for _, size := range []int64{-1, math.MaxInt32 + 1} {
		targets, invalid := instancegroup.NewPoolTargets(map[string]int64{"workers": 1, "idle": size})
		if targets.Len() != 0 || invalid == nil || invalid.Pool != "idle" || invalid.Size != size {
			t.Fatalf("size %d: got %d targets and error %+v", size, targets.Len(), invalid)
		}
	}
}
