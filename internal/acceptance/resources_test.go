package acceptance

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var clusterTypeRef = "/v1/regions/" + accRegion + "/compute/cluster-types/" + accClusterType

func TestComputeUsesConfiguredControlPlanePool(t *testing.T) {
	t.Parallel()
	const controlPlane = "api"
	ignores := computeClusterImportIgnore(controlPlane)
	if got, want := ignores, []string{"node_pool.%", "node_pool.api."}; !slices.Equal(got, want) {
		t.Errorf("cluster import ignore = %v, want %v", got, want)
	}
	const worker = "node_pool.api-workers.node_count"
	for _, ignore := range ignores {
		if strings.HasPrefix(worker, ignore) {
			t.Errorf("import filter %q marks prefix-sharing worker %q ignored", ignore, worker)
		}
	}
	state := &terraform.State{Modules: []*terraform.ModuleState{{
		Path: []string{"root"},
		Resources: map[string]*terraform.ResourceState{
			instanceGroupDataAddr: {Primary: &terraform.InstanceState{Attributes: map[string]string{
				"node_pools.api.desired_count":                   "1",
				"node_pools." + accWorkerPool + ".desired_count": "2",
			}}},
		},
	}}}
	if err := computeInstanceGroupControlPlaneCheck(controlPlane)(state); err != nil {
		t.Errorf("api control-plane pool check failed: %v", err)
	}
	delete(state.RootModule().Resources[instanceGroupDataAddr].Primary.Attributes, "node_pools.api.desired_count")
	if err := computeInstanceGroupControlPlaneCheck(controlPlane)(state); err == nil {
		t.Error("control-plane pool check passed without the configured pool")
	}
	if config := everyPoolInstanceGroupConfig("fixture", 2, controlPlane); !strings.Contains(strings.Join(strings.Fields(config), " "), `"api" = { size = 1 }`) {
		t.Errorf("every-pool config doesn't name the configured control plane:\n%s", config)
	}
}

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
func computeClusterImportIgnore(controlPlane string) []string {
	return []string{"node_pool.%", "node_pool." + controlPlane + "."}
}

func computeInstanceGroupControlPlaneCheck(controlPlane string) resource.TestCheckFunc {
	return recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+controlPlane+".desired_count", "1")
}

func everyPoolInstanceGroupConfig(name string, size int, controlPlane string) string {
	config := fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = "acceptance"
  node_pool = {
    "`+controlPlane+`" = { size = 1 }
    "`+accWorkerPool+`" = { size = %d }
  }
}
`, instanceGroupType, name, clusterTypeRef, size)
	return string(hclwrite.Format([]byte(config)))
}

func TestAccCompute_Cluster(t *testing.T) {
	t.Parallel()
	const name = "acc-cluster"
	start := poolStart(2)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{
				Config: clusterConfig(name, start),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					known(clusterAddr, "security_groups", knownvalue.ListExact(nil)),
					known(clusterAddr, "storage_ceiling_gib", knownvalue.Null()),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(clusterAddr, "id", name),
					recordTestCheckResourceAttr(clusterAddr, "state", "active"),
					resource.TestCheckResourceAttr(clusterAddr, "security_groups.#", "0"),
					resource.TestCheckNoResourceAttr(clusterAddr, "storage_ceiling_gib"),
					// The scope has to reach state, or a later provider-block
					// change retargets this resource instead of replacing it.
					recordTestCheckResourceAttr(clusterAddr, "region", accRegion),
					recordTestCheckResourceAttr(clusterAddr, "project", accProject),
				),
			},
			{
				Config:   clusterConfig(name, start),
				PlanOnly: true, // the second plan is empty
			},
			{
				Config: clusterConfig(name, start+1), // scale in place
				Check: recordTestCheckResourceAttr(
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
				ImportStateVerifyIgnore: computeClusterImportIgnore(accControlPlanePool),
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
				ImportStateVerifyIgnore: computeClusterImportIgnore(accControlPlanePool),
			},
		},
	})
}

func TestAccCompute_InstanceGroup(t *testing.T) {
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
					recordTestCheckResourceAttr(instanceGroupAddr, "id", name),
					recordTestCheckResourceAttr(instanceGroupAddr, "region", accRegion),
					recordTestCheckResourceAttr(instanceGroupAddr, "project", accProject),
					recordTestCheckResourceAttr(instanceGroupAddr, "node_pool.%", "1"),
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
					recordTestCheckResourceAttr(instanceGroupAddr, "node_pool."+accWorkerPool+".size", "2"),
					recordTestCheckResourceAttr(instanceGroupAddr, "node_pool.%", "1"),
					recordTestCheckResourceAttr(instanceGroupDataAddr, "node_pools."+accWorkerPool+".desired_count", "2"),
					computeInstanceGroupControlPlaneCheck(accControlPlanePool),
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
