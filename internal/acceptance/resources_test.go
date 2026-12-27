package acceptance

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var clusterTypeRef = "/v1/regions/" + accRegion + "/compute/cluster-types/" + accClusterType

var (
	clusterType       = provider.ResourceName("kubernetes_cluster")
	instanceGroupType = provider.ResourceName("instance_group")
	clusterAddr       = clusterType + ".test"
	instanceGroupAddr = instanceGroupType + ".test"
)

func clusterConfig(name string, count int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance"
  node_pool = {
    "`+accWorkerPool+`" = { node_count = %d }
  }
}
`, clusterType, name, clusterTypeRef, count)
}

func instanceGroupConfig(name string, size int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance"
  node_pool = {
    "`+accWorkerPool+`" = { size = %d }
  }
}
`, instanceGroupType, name, clusterTypeRef, size)
}

// everyPoolInstanceGroupConfig names both of the ClusterType's pools, so an
// import, which reads every pool, plans nothing.
func everyPoolInstanceGroupConfig(name string, size int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance"
  node_pool = {
    "control-plane" = { size = 1 }
    "`+accWorkerPool+`"   = { size = %d }
  }
}
`, instanceGroupType, name, clusterTypeRef, size)
}

func TestAccCluster(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster"
	start := poolStart(2)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: clusterConfig(name, start),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(clusterAddr, "id", name),
					resource.TestCheckResourceAttr(clusterAddr, "state", "active"),
					// The scope has to reach state, or a later provider-block
					// change retargets this resource instead of replacing it.
					resource.TestCheckResourceAttr(clusterAddr, "region", accRegion),
					resource.TestCheckResourceAttr(clusterAddr, "project", accProject),
				),
			},
			{
				Config:   clusterConfig(name, start),
				PlanOnly: true, // the second plan is empty
			},
			{
				Config: clusterConfig(name, start+1), // scale in place
				Check: resource.TestCheckResourceAttr(
					clusterAddr, "node_pool."+accWorkerPool+".node_count", strconv.Itoa(start+1)),
			},
			{
				Config:            clusterConfig(name, start+1),
				ResourceName:      clusterAddr,
				ImportState:       true,
				ImportStateId:     name,
				ImportStateVerify: true,
				// The same as the scoped import below, for the same reasons.
				// The bare id has to land in the same scope, so region and
				// project are compared.
				ImportStateVerifyIgnore: []string{"node_pool.%", "node_pool.control-plane"},
			},
			{
				Config:            clusterConfig(name, start+1),
				ResourceName:      clusterAddr,
				ImportState:       true,
				ImportStateId:     accRegion + "/" + accProject + "/" + name,
				ImportStateVerify: true,
				// An import adopts every pool, so the pool count and the
				// control-plane pool the configuration doesn't manage are
				// ignored. The gpu-workers count is still compared, and so is
				// the cluster type: bound at its current version, the import
				// records the unversioned spelling the configuration used.
				ImportStateVerifyIgnore: []string{"node_pool.%", "node_pool.control-plane"},
			},
		},
	})
}

func TestAccInstanceGroup(t *testing.T) {
	t.Parallel()
	const name = "acc-hosts"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{
				// The platform creates the control-plane pool too, which the
				// configuration doesn't name, so it stays out of state.
				Config: instanceGroupConfig(name, 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(instanceGroupAddr, "id", name),
					resource.TestCheckResourceAttr(instanceGroupAddr, "region", accRegion),
					resource.TestCheckResourceAttr(instanceGroupAddr, "project", accProject),
					resource.TestCheckResourceAttr(instanceGroupAddr, "node_pool.%", "1"),
				),
			},
			{
				Config:   instanceGroupConfig(name, 1),
				PlanOnly: true,
			},
			{
				// The scale grows the named pool and leaves the other alone.
				Config: instanceGroupConfig(name, 2) + fmt.Sprintf(`
data %q "read" {
  id         = %q
  depends_on = [%s.test]
}
`, instanceGroupType, name, instanceGroupType),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(instanceGroupAddr, "node_pool."+accWorkerPool+".size", "2"),
					resource.TestCheckResourceAttr(instanceGroupAddr, "node_pool.%", "1"),
					resource.TestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+accWorkerPool+".desired_count", "2"),
					resource.TestCheckResourceAttr(instanceGroupDataAddr, "node_pools.control-plane.desired_count", "1"),
				),
			},
			{
				Config:                  instanceGroupConfig(name, 2),
				ResourceName:            instanceGroupAddr,
				ImportState:             true,
				ImportStateId:           accRegion + "/" + accProject + "/" + name,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"node_pool"},
			},
		},
	})
}
