package acceptance

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// The plural data sources' `tags`, `display_name_regex` and `state` filters,
// read through Terraform against the fake. The tests that list a whole
// project's networks or groups do it in a project of their own.

var (
	securityGroupsType = provider.ResourceName("security_groups")
	peeringsType       = provider.ResourceName("vpc_peerings")
)

func filterNetworkConfig(label, id, displayName, env string) string {
	return fmt.Sprintf(`
resource %q %q {
  id           = %q
  display_name = %q
  tags         = { suite = "acc-filters", env = %q }
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
    mtu          = 9000
  }
}
`, networkType, label, id, displayName, env)
}

// Three networks, one matching all three filters. Each of the other two
// fails exactly one of them, so a filter that did nothing would show up as a
// second row.
func TestAccDataSourceFilters_NetworksDataSourceFiltersOnTagsNameAndState(t *testing.T) {
	t.Parallel()
	list := "data." + networksType + ".prod"
	project := ownProject(t, "acc-networks-filtered")
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: stepsInProject(project, []resource.TestStep{{
			Config: filterNetworkConfig("a", "acc-filter-net-a", "prod-a", "prod") +
				filterNetworkConfig("b", "acc-filter-net-b", "lab-b", "prod") +
				filterNetworkConfig("c", "acc-filter-net-c", "prod-c", "lab") + fmt.Sprintf(`
data %q "prod" {
  tags               = { suite = "acc-filters", env = "prod" }
  display_name_regex = "^prod-"
  state              = "active"
  depends_on         = [%s.a, %s.b, %s.c]
}

data %q "none" {
  tags       = { suite = "acc-filters" }
  state      = "failed"
  depends_on = [%s.a, %s.b, %s.c]
}
`, networksType, networkType, networkType, networkType, networksType, networkType, networkType, networkType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "networks.#", "1"),
				recordTestCheckResourceAttr(list, "ids.#", "1"),
				recordTestCheckResourceAttr(list, "ids.0", "acc-filter-net-a"),
				recordTestCheckResourceAttr(list, "networks.0.display_name", "prod-a"),
				// Two: the configuration's own, and not the create token the
				// provider adds to find a create whose answer was lost.
				recordTestCheckResourceAttr(list, "networks.0.tags.%", "2"),
				recordTestCheckResourceAttr(list, "networks.0.tags.env", "prod"),
				recordTestCheckResourceAttr(list, "networks.0.tags.suite", "acc-filters"),
				recordTestCheckResourceAttr("data."+networksType+".none", "networks.#", "0"),
			),
		}}),
	})
}

// `state` is the one filter the security group list takes itself, so this is
// the path that sends it. The other two still run in the provider. Each
// group but the kept one fails exactly one filter, so dropping any filter
// lets a second group through, and `failed` has to find none of them.
func TestAccDataSourceFilters_SecurityGroupDataSourceFiltersOnTagsNameAndState(t *testing.T) {
	t.Parallel()
	list := "data." + securityGroupsType + ".mine"
	project := ownProject(t, "acc-groups-filtered")
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(securityGroupType, securityGroupPath),
		Steps: stepsInProject(project, []resource.TestStep{{
			Config: fmt.Sprintf(`
resource %[1]q "kept" {
  id           = "acc-filter-sg-kept"
  display_name = "web-kept"
  tags         = { suite = "acc-filters-sg" }
`+denyIngress+`
}

# Fails only the tags filter.
resource %[1]q "other_tag" {
  id           = "acc-filter-sg-other-tag"
  display_name = "web-other-tag"
  tags         = { suite = "acc-filters-sg-other" }
`+denyIngress+`
}

# Fails only the regex.
resource %[1]q "other_name" {
  id           = "acc-filter-sg-other-name"
  display_name = "db-other-name"
  tags         = { suite = "acc-filters-sg" }
`+denyIngress+`
}

data %[2]q "mine" {
  tags               = { suite = "acc-filters-sg" }
  display_name_regex = "^web-"
  state              = "active"
  depends_on         = [%[1]s.kept, %[1]s.other_tag, %[1]s.other_name]
}

# Fails only the state filter.
data %[2]q "failed" {
  tags               = { suite = "acc-filters-sg" }
  display_name_regex = "^web-"
  state              = "failed"
  depends_on         = [%[1]s.kept, %[1]s.other_tag, %[1]s.other_name]
}
`, securityGroupType, securityGroupsType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "security_groups.#", "1"),
				recordTestCheckResourceAttr(list, "ids.0", "acc-filter-sg-kept"),
				// One: the create token stays out of what's reported.
				recordTestCheckResourceAttr(list, "security_groups.0.tags.%", "1"),
				recordTestCheckResourceAttr(list, "security_groups.0.tags.suite", "acc-filters-sg"),
				recordTestCheckResourceAttr(list, "security_groups.0.state", "active"),
				recordTestCheckResourceAttr("data."+securityGroupsType+".failed", "security_groups.#", "0"),
			),
		}}),
	})
}

// A peering carries tags and a display name too, and the list now reports
// both, so what the filter matched can be read back. Each peering but the
// tagged one fails exactly one filter, and `failed` has to find none.
func TestAccDataSourceFilters_VPCPeeringDataSourceFiltersOnTagsAndName(t *testing.T) {
	t.Parallel()
	const cluster = "acc-filter-peer-owner"
	var remote = "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	var remote2 = "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-serving"
	var remote3 = "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-batch"
	list := "data." + peeringsType + ".tagged"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(peeringType, peeringPath),
			checkGone(clusterType, clusterPath),
		),
		Steps: []resource.TestStep{{
			Config: vpcOwnerConfig(cluster) + fmt.Sprintf(`
resource %[1]q "tagged" {
  id           = "acc-filter-peer-tagged"
  vpc          = "vpc-%[3]s"
  remote_vpc   = %[5]q
  display_name = "to-inference"
  tags         = { route = "inference" }
  depends_on   = [%[4]s.test]
}

# Fails only the tags filter.
resource %[1]q "plain" {
  id           = "acc-filter-peer-plain"
  vpc          = "vpc-%[3]s"
  remote_vpc   = %[6]q
  display_name = "to-inference-too"
  depends_on   = [%[4]s.test]
}

# Fails only the regex.
resource %[1]q "renamed" {
  id           = "acc-filter-peer-renamed"
  vpc          = "vpc-%[3]s"
  remote_vpc   = %[7]q
  display_name = "batch-link"
  tags         = { route = "inference" }
  depends_on   = [%[4]s.test]
}

data %[2]q "tagged" {
  vpc                = "vpc-%[3]s"
  tags               = { route = "inference" }
  display_name_regex = "^to-"
  state              = "active"
  depends_on         = [%[1]s.tagged, %[1]s.plain, %[1]s.renamed]
}

# Fails only the state filter.
data %[2]q "failed" {
  vpc                = "vpc-%[3]s"
  tags               = { route = "inference" }
  display_name_regex = "^to-"
  state              = "failed"
  depends_on         = [%[1]s.tagged, %[1]s.plain, %[1]s.renamed]
}
`, peeringType, peeringsType, cluster, clusterType, remote, remote2, remote3),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "peerings.#", "1"),
				recordTestCheckResourceAttr(list, "peerings.0.id", "acc-filter-peer-tagged"),
				recordTestCheckResourceAttr(list, "peerings.0.display_name", "to-inference"),
				// One: the create token stays out of what's reported.
				recordTestCheckResourceAttr(list, "peerings.0.tags.%", "1"),
				recordTestCheckResourceAttr(list, "peerings.0.tags.route", "inference"),
				recordTestCheckResourceAttr("data."+peeringsType+".failed", "peerings.#", "0"),
			),
		}},
	})
}

// The organizations come from the fake's fixture, so nothing is created:
// `org-empty` is the one whose display name is exactly "empty".
func TestAccDataSourceFilters_OrganizationDataSourceFiltersOnName(t *testing.T) {
	fakeOnly(t, "it reads the empty organization the fake seeds")
	t.Parallel()
	list := "data." + organizationsType + ".empty"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "empty" {
  display_name_regex = "^empty$"
}
`, organizationsType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "ids.#", "1"),
				recordTestCheckResourceAttr(list, "ids.0", "org-empty"),
			),
		}},
	})
}

// Every host in the fake is running, so `stopped` keeps none of a group's
// hosts and `running` keeps them all: two workers and the control-plane host
// the platform adds. The state goes to the platform as `inStates`.
func TestAccDataSourceFilters_InstancesDataSourceFiltersOnState(t *testing.T) {
	t.Parallel()
	const group = "acc-filter-hosts"
	running, stopped := "data."+instancesType+".running", "data."+instancesType+".stopped"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{{
			Config: instanceGroupConfig(group, 2) + fmt.Sprintf(`
data %q "running" {
  instance_group = %s.test.id
  state          = "running"
}

data %q "stopped" {
  instance_group = %s.test.id
  state          = "stopped"
}
`, instancesType, instanceGroupType, instancesType, instanceGroupType),
			Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(running, "instances.#", "3"),
				recordTestCheckResourceAttr(stopped, "instances.#", "0"),
				recordTestCheckResourceAttr(stopped, "ids.#", "0"),
			),
		}},
	})
}

// Replacing a group leaves a deleted record of each instance the old one
// held, which an ordinary read leaves out. `state = "deleted"` finds them,
// because the platform turns `showDeleted` on for that state. Shrinking the
// pool is the change that replaces, since the platform has no scale-down.
// Each group also holds the control-plane host the platform adds.
// The data sources depend on the group so they're read after the
// replacement, not at plan.
func TestAccDataSourceFilters_InstancesDataSourceFindsDeletedRecords(t *testing.T) {
	t.Parallel()
	const group = "acc-filter-released"
	deleted, running := "data."+instancesType+".deleted", "data."+instancesType+".running"
	reads := fmt.Sprintf(`
data %[1]q "deleted" {
  instance_group = %[2]s.test.id
  state          = "deleted"
  depends_on     = [%[2]s.test]
}

data %[1]q "running" {
  instance_group = %[2]s.test.id
  state          = "running"
  depends_on     = [%[2]s.test]
}
`, instancesType, instanceGroupType)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{
				Config: instanceGroupConfig(group, 2) + reads,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(deleted, "instances.#", "0"),
					recordTestCheckResourceAttr(running, "instances.#", "3"),
				),
			},
			{
				Config: permitReplace(t, instanceGroupConfig(group, 1), instanceGroupType) + reads,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(deleted, "instances.#", "3"),
					recordTestCheckResourceAttr(deleted, "instances.0.state", "deleted"),
					recordTestCheckResourceAttr(running, "instances.#", "2"),
				),
			},
		},
	})
}

// A pattern RE2 can't compile, a state the platform doesn't have, a tag
// filter with a null value, or asking for only deprecated types while
// excluding them, fails the plan on the attribute. Nothing is read: the step is plan-only and the
// fake would answer a read.
func TestAccDataSourceFilters_DataSourceFiltersAreCheckedAtPlan(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ config, want string }{
		"regex": {
			config: fmt.Sprintf("data %q \"bad\" {\n  display_name_regex = \"(prod\"\n}\n", vpcsType),
			want:   `Not a regular expression`,
		},
		"state": {
			config: fmt.Sprintf("data %q \"bad\" {\n  state = \"running\"\n}\n", vpcsType),
			want:   `value must be one of`,
		},
		"null tag": {
			config: fmt.Sprintf("data %q \"bad\" {\n  tags = { env = null }\n}\n", networksType),
			want:   `A tag filter value is null`,
		},
		"deprecated excluded": {
			config: fmt.Sprintf("data %q \"bad\" {\n  status             = \"deprecated\"\n  include_deprecated = false\n}\n",
				provider.ResourceName("cluster_types")),
			want: `Deprecated types excluded and asked for`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config:      tc.config,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

func TestAccDataSourceFilters_InstancesByClusterUID(t *testing.T) {
	fakeOnly(t, "it checks cluster hosts from the fake's training type")
	t.Parallel()
	config := clusterConfig("acc-filter-cluster", 2) + fmt.Sprintf(`
data %[1]q "workers" {
  cluster_uid = %[2]s.uid
  node_pool   = %[3]q
  state       = "running"
}

data %[4]q "worker" {
  id = data.%[1]s.workers.ids[0]
}
`, instancesType, clusterAddr, accWorkerPool, instanceType)
	list, one := "data."+instancesType+".workers", "data."+instanceType+".worker"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: config, Check: resource.ComposeAggregateTestCheckFunc(
				recordTestCheckResourceAttr(list, "instances.#", "2"),
				recordTestCheckResourceAttr(list, "ids.#", "2"),
				recordTestCheckResourceAttrPair(list, "instances.0.cluster_uid", clusterAddr, "uid"),
				recordTestCheckResourceAttrPair(list, "instances.1.cluster_uid", clusterAddr, "uid"),
				recordTestCheckResourceAttr(list, "instances.0.node_pool", accWorkerPool),
				recordTestCheckResourceAttrSet(list, "instances.0.node_pool_uid"),
				recordTestCheckResourceAttrPair(list, "instances.0.node_pool_uid", list, "instances.1.node_pool_uid"),
				resource.TestCheckNoResourceAttr(list, "instances.0.instance_group"),
				recordTestCheckResourceAttrPair(one, "node_pool_uid", list, "instances.0.node_pool_uid"),
				recordTestCheckResourceAttrPair(one, "cluster_uid", clusterAddr, "uid"),
			)},
			{Config: config, PlanOnly: true},
		},
	})
}
