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
