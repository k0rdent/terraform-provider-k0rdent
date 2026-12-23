package acceptance

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	versionsType = provider.ResourceName("cluster_type_versions")
	versionType  = provider.ResourceName("cluster_type_version")
	versionsAddr = "data." + versionsType + ".history"
	versionAddr  = "data." + versionType + ".pinned"
)

// A cluster type's version history is what the API can answer. The two things
// worth asserting are that it comes back oldest first and that each entry carries the
// Kubernetes version the list record does not.
func TestAccClusterCatalog_ClusterTypeVersions(t *testing.T) {
	fakeOnly(t, "it checks the versions the fake seeds for its cluster type")
	t.Parallel()
	config := fmt.Sprintf(`
data %q "history" {
  cluster_type = "`+accClusterType+`"
}
`, versionsType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(versionsAddr, "versions.#", "4"),

				// Oldest first. Index 0 being version 1 is the assertion; a
				// provider that sorted or reversed would fail here.
				recordTestCheckResourceAttr(versionsAddr, "versions.0.version", "1"),
				recordTestCheckResourceAttr(versionsAddr, "versions.0.status", "deprecated"),
				recordTestCheckResourceAttr(versionsAddr, "versions.3.version", "4"),
				recordTestCheckResourceAttr(versionsAddr, "versions.3.status", "draft"),

				// The fan-out. `listClusterTypeVersions` carries no k0s version,
				// so a value here proves the per-entry read happened.
				recordTestCheckResourceAttr(versionsAddr, "versions.0.kubernetes_version", "v1.34.0+k0s.0"),
				recordTestCheckResourceAttr(versionsAddr, "versions.1.kubernetes_version", "v1.35.1+k0s.0"),

				// Two versions, one Kubernetes version. A module that treated
				// this list as a list of distinct Kubernetes versions would be
				// reading it wrong, and the fixture says so.
				recordTestCheckResourceAttr(versionsAddr, "versions.2.kubernetes_version", "v1.35.1+k0s.0"),

				// Version-scoped, which is the whole reason to read this.
				recordTestCheckResourceAttr(versionsAddr, "versions.1.self_link",
					"/v1/regions/"+accRegion+"/compute/cluster-types/"+accClusterType+"/versions/"+accClusterTypeV2ID),
				recordTestCheckResourceAttr(versionsAddr, "versions.0.created_at", "2026-01-04T09:00:00Z"),
			),
		}},
	})
}

func TestAccClusterCatalog_ClusterTypeVersionsFilterByStatus(t *testing.T) {
	fakeOnly(t, "it checks the versions the fake seeds for its cluster type")
	t.Parallel()
	config := fmt.Sprintf(`
data %q "history" {
  cluster_type = "`+accClusterType+`"
  status       = "available"
}
`, versionsType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(versionsAddr, "versions.#", "2"),
				recordTestCheckResourceAttr(versionsAddr, "versions.0.version", "2"),
				recordTestCheckResourceAttr(versionsAddr, "versions.1.version", "3"),
			),
		}},
	})
}

func TestAccClusterCatalog_NodePoolLabelsAndTaints(t *testing.T) {
	fakeOnly(t, "it checks the labels and taints the fake seeds")
	t.Parallel()
	clusterTypeDS := provider.ResourceName("cluster_type")
	headAddr := "data." + clusterTypeDS + ".head"
	config := fmt.Sprintf(`
data %q "head" {
  id = %q
}

data %q "pinned" {
  cluster_type = %q
  version_id   = %q
}
`, clusterTypeDS, accClusterType, versionType, accClusterType, accClusterTypeV2ID)
	var checks []resource.TestCheckFunc
	for _, addr := range []string{headAddr, versionAddr} {
		checks = append(checks,
			recordTestCheckResourceAttr(addr, "node_pools.1.labels.%", "2"),
			recordTestCheckResourceAttr(addr, "node_pools.1.labels.accelerator", "gpu"),
			recordTestCheckResourceAttr(addr, "node_pools.1.labels.node.kubernetes.io/gpu", "true"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.#", "2"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.0.key", "accelerator"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.0.effect", "NoExecute"),
			resource.TestCheckNoResourceAttr(addr, "node_pools.1.taints.0.value"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.1.key", "gpu"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.1.value", "reserved"),
			recordTestCheckResourceAttr(addr, "node_pools.1.taints.1.effect", "NoSchedule"),
			resource.TestCheckNoResourceAttr(addr, "node_pools.0.labels"),
			resource.TestCheckNoResourceAttr(addr, "node_pools.0.taints"),
		)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: config, Check: resource.ComposeAggregateTestCheckFunc(checks...)},
			{Config: config, PlanOnly: true},
		},
	})
}

// The platform answers 422 rather than an empty list, so the plan is where this
// belongs. Without the validator it is a failed apply.
func TestAccClusterCatalog_ClusterTypeVersionsRejectsAnUnknownStatus(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
data %q "history" {
  cluster_type = "`+accClusterType+`"
  status       = "retired"
}
`, versionsType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      config,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)status.*value must be one of`),
		}},
	})
}

// A pinned read is the version-scoped `self_link`, which is what stops a new
// ClusterType version moving a cluster underneath its configuration.
func TestAccClusterCatalog_ClusterTypeVersionPinned(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
data %q "pinned" {
  cluster_type = "`+accClusterType+`"
  version_id   = "`+accClusterTypeV2ID+`"
}
`, versionType)
	k8s := recordTestCheckResourceAttr(versionAddr, "kubernetes_version", "v1.35.1+k0s.0")
	if realAPI {
		config += fmt.Sprintf(`
data %q "all" {
  cluster_type = "`+accClusterType+`"
}
`, versionsType)
		k8s = checkPinnedMatchesHistory("data."+versionsType+".all", accClusterTypeV2ID)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(versionAddr, "version", "2"),
				recordTestCheckResourceAttr(versionAddr, "status", "available"),
				k8s,
				recordTestCheckResourceAttr(versionAddr, "self_link",
					"/v1/regions/"+accRegion+"/compute/cluster-types/"+accClusterType+"/versions/"+accClusterTypeV2ID),
				// The snapshot carries the pools, which is what makes it usable
				// for anything beyond pinning.
				recordTestCheckResourceAttr(versionAddr, "node_pools.#", "2"),
			),
		}},
	})
}

// checkPinnedMatchesHistory checks that the pinned version's
// kubernetes_version is the one the history at historyAddr lists for id. A
// real landscape's seeded versions decide the value, where the fake's is
// v1.35.1+k0s.0.
func checkPinnedMatchesHistory(historyAddr, id string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		pinned, ok := s.RootModule().Resources[versionAddr]
		if !ok {
			return fmt.Errorf("%s isn't in the state", versionAddr)
		}
		history, ok := s.RootModule().Resources[historyAddr]
		if !ok {
			return fmt.Errorf("%s isn't in the state", historyAddr)
		}
		got := pinned.Primary.Attributes["kubernetes_version"]
		attrs := history.Primary.Attributes
		for i := 0; ; i++ {
			v, ok := attrs[fmt.Sprintf("versions.%d.version_id", i)]
			if !ok {
				return fmt.Errorf("%s lists no version %s", historyAddr, id)
			}
			if v != id {
				continue
			}
			if want := attrs[fmt.Sprintf("versions.%d.kubernetes_version", i)]; got == "" || got != want {
				return fmt.Errorf("the pinned version's kubernetes_version is %q and the history's is %q", got, want)
			}
			return nil
		}
	}
}

// A malformed id is a 400 whose message names the path parameter. Answering it
// here names the attribute instead, and costs no round trip.
func TestAccClusterCatalog_ClusterTypeVersionRejectsAMalformedID(t *testing.T) {
	t.Parallel()
	config := fmt.Sprintf(`
data %q "pinned" {
  cluster_type = "`+accClusterType+`"
  version_id   = "version-two"
}
`, versionType)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      config,
			ExpectError: regexp.MustCompile(`Not a version id`),
		}},
	})
}

func TestAccClusterCatalog_SelectExactVersion(t *testing.T) {
	fakeOnly(t, "it compares two versions of the fake's training type")
	t.Parallel()
	head := provider.ResourceName("cluster_type")
	config := fmt.Sprintf(`
data %[1]q "head" {
  id = %[2]q
}

data %[3]q "history" {
  cluster_type       = %[2]q
  status             = "available"
  display_name_regex = "^GPU training"
  version            = 2
}

data %[4]q "pinned" {
  cluster_type = data.%[3]s.history.cluster_type
  version_id   = one(data.%[3]s.history.versions).version_id
}
`, head, accClusterType, versionsType, versionType)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: config, Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(versionsAddr, "versions.#", "1"),
				recordTestCheckResourceAttr(versionAddr, "version_id", accClusterTypeV2ID),
				recordTestCheckResourceAttr("data."+head+".head", "network_operator_profile", "fabric-v3"),
				recordTestCheckResourceAttr(versionAddr, "network_operator_profile", "fabric-v2"),
				recordTestCheckResourceAttr(versionAddr, "control_plane_type", "standalone"),
				recordTestCheckResourceAttr(versionAddr, "k0s_network_provider", "calico"),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.id", accWorkerPool),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.role", "worker"),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.machine_type", "/v1/regions/"+accRegion+"/compute/machine-types/fake-"+accWorkerPool),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.node_count_min", "0"),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.node_count_default", "2"),
				recordTestCheckResourceAttr(versionAddr, "node_pools.1.node_count_max", "16"),
			)},
			{Config: config, PlanOnly: true},
		},
	})
}
