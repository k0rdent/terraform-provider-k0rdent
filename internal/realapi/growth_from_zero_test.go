package realapi

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestOnlyAOneWorkerTypeGrowsFromZero(t *testing.T) {
	t.Parallel()
	pool := func(id string, role k0rdent.NodePoolRole, least, most, usual int32) k0rdent.ClusterTypeNodePool {
		return k0rdent.ClusterTypeNodePool{Id: id, Role: role, NodeCountMin: &least, NodeCountMax: &most, NodeCountDefault: &usual, MachineType: "types/gpu"}
	}
	control := pool("cp", k0rdent.NodePoolRoleControlPlane, 1, 1, 1)
	workers := func(least, most int32) k0rdent.ClusterTypeNodePool {
		return pool("workers", k0rdent.NodePoolRoleWorker, least, most, 1)
	}
	for _, tc := range []struct {
		name     string
		pools    []k0rdent.ClusterTypeNodePool
		budget   int64
		fromZero bool
		grown    int
	}{
		{"one worker at most", []k0rdent.ClusterTypeNodePool{control, workers(0, 1)}, 3, true, 1},
		{"room for two", []k0rdent.ClusterTypeNodePool{control, workers(0, 2)}, 3, false, 2},
		{"room for two and no budget for it", []k0rdent.ClusterTypeNodePool{control, workers(0, 2)}, 2, false, 0},
		{"never empty", []k0rdent.ClusterTypeNodePool{control, workers(1, 1)}, 3, false, 0},
		{"another pool has room", []k0rdent.ClusterTypeNodePool{control, workers(0, 1), pool("z", k0rdent.NodePoolRoleWorker, 0, 4, 0)}, 2, false, 0},
		{"no worker pool", []k0rdent.ClusterTypeNodePool{control}, 3, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plain := PlanPoolWalkthrough(tc.pools, true, true, tc.budget)
			got := plain.OrGrowthFromZero(tc.pools)
			if got.FromZero != tc.fromZero || got.Grown != tc.grown {
				t.Fatalf("layout %+v, want growth from zero %t to %d", got, tc.fromZero, tc.grown)
			}
			if !tc.fromZero {
				if got != plain {
					t.Errorf("the layout changed from %+v to %+v", plain, got)
				}
				return
			}
			if got.Peak() != 3 || got.MachineNeeds(tc.pools)["gpu"] != 3 || got.GrowSkip != "" || got.grownFrom() != 0 {
				t.Errorf("layout %+v peaks at %d and needs %v, want 3 servers and no skip", got, got.Peak(), got.MachineNeeds(tc.pools))
			}
		})
	}
	if l := PlanPoolWalkthrough([]k0rdent.ClusterTypeNodePool{control, workers(0, 1)}, true, true, math.MaxInt64); l.Grown != 0 {
		t.Errorf("a pool of one grew to %d without the growth from zero", l.Grown)
	}
}

func TestGrowthFromZeroNeedsTheEmptyPoolsChecks(t *testing.T) {
	hw := &hwRun{onSwitches: slices.Clone(hwBuildOn), layout: PoolWalkthroughLayout{Primary: "w", Control: "cp", Initial: 1, Grown: 1, FromZero: true}}
	for _, landscape := range []bool{false, true} {
		steps := hw.expectedSteps(landscape)
		for _, step := range []string{"empty-apply", "empty-replan", "empty-state", "empty-nodes", "grow-apply", "grow-nodes"} {
			if !slices.Contains(steps, poolStep+step) {
				t.Errorf("landscape %t: the record doesn't need %s", landscape, step)
			}
		}
		if slices.Contains(steps, poolStep+"grow-worker") != landscape {
			t.Errorf("landscape %t: the record needs the growth's own result = %t", landscape, !landscape)
		}
	}
	if said := hw.recordBuild()["pool_metadata_growth"]; !strings.HasPrefix(said, "0 to 1") {
		t.Errorf("the record says %q about the growth", said)
	}
}

// Once the pool is empty, no Node passes for the old one, so the new Node must have
// the changed label and taint.
func TestTheNodeAfterAnEmptyPoolNeedsTheUpdatedMetadata(t *testing.T) {
	t.Parallel()
	node := func(uid, label, taint string) walkthroughNode {
		var n walkthroughNode
		n.Metadata.Name, n.Metadata.UID = uid, uid
		n.Metadata.Labels = map[string]string{walkthroughPoolKey: label}
		n.Spec.Taints = []walkthroughTaint{walkthroughPoolTaint(taint)}
		return n
	}
	pool := &walkthroughPool{Value: updatedWorkerPool}
	pools := map[string]*walkthroughPool{"workers": pool}
	n := walkthroughNodes{seen: map[string]string{"old": "old"}}
	if err := n.observeNodes("empty", []walkthroughNode{node("old", updatedWorkerPool, updatedWorkerPool)}, pools); err == nil {
		t.Fatal("the pool passed as empty with its Node still there")
	}
	if err := n.observeNodes("empty", nil, pools); err != nil {
		t.Fatal(err)
	}
	pool.Count = 1
	for _, tc := range []struct {
		label, taint string
		passes       bool
	}{
		{"worker", "worker", false},
		{updatedWorkerPool, "worker", false},
		{"worker", updatedWorkerPool, false},
		{updatedWorkerPool, updatedWorkerPool, true},
	} {
		grown := n
		if err := grown.observeNodes("grow", []walkthroughNode{node("new", tc.label, tc.taint)}, pools); (err == nil) != tc.passes {
			t.Errorf("a new Node with label %s and taint %s: %v, want it to pass = %t", tc.label, tc.taint, err, tc.passes)
		}
	}
}
