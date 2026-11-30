package acceptance

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	networkType = provider.ResourceName("network")
	subnetType  = provider.ResourceName("subnet")
	vpcsType    = provider.ResourceName("vpcs")
	networkAddr = networkType + ".test"
	subnetAddr  = subnetType + ".test"
	vpcsAddr    = "data." + vpcsType + ".all"
)

// vlanResolves in a network's display name has the fake answer
// `vlan_id = "auto"` with VLAN 4001.
const vlanResolves = "fake-vlan-resolves"

func evpnConfig(name, displayName string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  display_name = %q
  tags         = { team = "ml" }
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
    mtu          = 9000
  }
}
`, networkType, name, displayName)
}

func subnetConfig(network, name string) string {
	return evpnConfig(network, "acceptance") + fmt.Sprintf(`
resource %q "test" {
  id               = %q
  network          = %s.test.id
  address_pool     = "/v1/regions/us-texas-1/networking/address-pools/tenant"
  prefix_length    = 24
  allocate_gateway = true
  exclude_ranges   = ["10.0.0.10-10.0.0.20"]
}
`, subnetType, name, networkType)
}

// The VLAN is the point of this test. The platform keeps `vlan.id` as the
// create sent it, so `"auto"` reads back as `"auto"`, and `vlan_id_resolved`
// reports it as it is.
func TestAccNetworkEVPN(t *testing.T) {
	t.Parallel()
	const name = "acc-fabric"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: evpnConfig(name, "acceptance"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(networkAddr, "id", name),
					resource.TestCheckResourceAttr(networkAddr, "type", "evpn"),
					resource.TestCheckResourceAttr(networkAddr, "state", "active"),
					resource.TestCheckResourceAttr(networkAddr, "region", "us-texas-1"),
					resource.TestCheckResourceAttr(networkAddr, "project", "demo"),
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id", "auto"),
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id_resolved", "auto"),
				),
			},
			{
				Config:   evpnConfig(name, "acceptance"),
				PlanOnly: true,
			},
			{
				Config: evpnConfig(name, "renamed"), // in place: one of three mutable fields
				Check: resource.TestCheckResourceAttr(
					networkAddr, "display_name", "renamed"),
			},
			{
				Config:            evpnConfig(name, "renamed"),
				ResourceName:      networkAddr,
				ImportState:       true,
				ImportStateId:     "us-texas-1/demo/" + name,
				ImportStateVerify: true,
			},
		},
	})
}

// A platform may answer `vlan_id = "auto"` with the id it picked. A provider
// that wrote that into the configured attribute would propose replacing the
// network on the second plan, and the PlanOnly step is what catches that.
func TestAccNetworkEVPNResolvedVLAN(t *testing.T) {
	t.Parallel()
	const name = "acc-fabric-resolved"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: evpnConfig(name, vlanResolves),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id", "auto"),
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id_resolved", "4001"),
				),
			},
			{Config: evpnConfig(name, vlanResolves), PlanOnly: true},
			{
				Config:            evpnConfig(name, vlanResolves),
				ResourceName:      networkAddr,
				ImportState:       true,
				ImportStateId:     "us-texas-1/demo/" + name,
				ImportStateVerify: true,
				// An import has no configured vlan_id, so it adopts the one the
				// platform reports. Every other attribute, including
				// vlan_id_resolved, has to match.
				ImportStateVerifyIgnore: []string{"evpn.vlan_id"},
			},
		},
	})
}

// The platform reports the PKey the create asked for, so it lands in both
// `pkey` and `pkey_allocated`, and one never asked for leaves both null.
func TestAccNetworkInfiniBand(t *testing.T) {
	t.Parallel()
	const name = "acc-ib"
	config := func(pkey string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
    %s
  }
}
`, networkType, name, pkey)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: config(`pkey = "0x10"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(networkAddr, "type", "infiniband"),
					resource.TestCheckResourceAttr(networkAddr, "infiniband.pkey", "0x10"),
					resource.TestCheckResourceAttr(networkAddr, "infiniband.pkey_allocated", "0x10"),
				),
			},
			{Config: config(`pkey = "0x10"`), PlanOnly: true},
			// The platform holds 0x10, so another PKey is another network.
			{
				Config:      config(`pkey = "0x20"`),
				PlanOnly:    true,
				ExpectError: refusal("infiniband", "network"),
			},
		},
	})
}

func TestAccNetworkInfiniBandWithoutAPKey(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-nopkey"
	config := fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
  }
}
`, networkType, name)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(networkAddr, "infiniband.pkey"),
					resource.TestCheckNoResourceAttr(networkAddr, "infiniband.pkey_allocated"),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A subnet is create-and-destroy only, so the lifecycle worth covering is the
// CIDR arriving late and `exclude_ranges` never coming back.
func TestAccSubnet(t *testing.T) {
	t.Parallel()
	const network, name = "acc-subnet-net", "acc-pods"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: subnetConfig(network, name),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(subnetAddr, "id", name),
					resource.TestCheckResourceAttr(subnetAddr, "state", "active"),
					resource.TestCheckResourceAttrSet(subnetAddr, "cidr"),
					resource.TestCheckResourceAttrSet(subnetAddr, "gateway"),
					resource.TestCheckResourceAttr(subnetAddr, "exclude_ranges.0", "10.0.0.10-10.0.0.20"),
				),
			},
			{
				Config:   subnetConfig(network, name),
				PlanOnly: true,
			},
			{
				Config:            subnetConfig(network, name),
				ResourceName:      subnetAddr,
				ImportState:       true,
				ImportStateId:     "us-texas-1/demo/" + network + "/" + name,
				ImportStateVerify: true,
			},
		},
	})
}

// The platform answers an unset `displayName` or `description` as "", not by
// leaving it out. To a configuration that never set either, that has to stay
// null, or the first apply fails as an inconsistent result and taints a subnet
// that exists.
func TestAccSubnetWithoutMetadataStaysNull(t *testing.T) {
	t.Parallel()
	const network, name = "acc-nometa-net", "acc-nometa"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: subnetWithoutRangesConfig(network, name, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(subnetAddr, "display_name"),
					resource.TestCheckNoResourceAttr(subnetAddr, "description"),
					resource.TestCheckNoResourceAttr(networkAddr, "description"),
				),
			},
			{Config: subnetWithoutRangesConfig(network, name, ""), PlanOnly: true},
		},
	})
}

// A VPC has no create operation: it exists because a cluster brought it into
// being. So the data source is exercised against a cluster, not on its own.
func TestAccVPCsDataSource(t *testing.T) {
	t.Parallel()
	const name = "acc-vpc-owner"
	project := ownProject(t, "acc-vpcs-list")
	// `depends_on` is load-bearing, not decoration. Nothing in this data
	// source's arguments refers to the cluster, so without it Terraform reads
	// the collection during plan, before the workflow that creates the
	// VPC has run, and the list comes back empty.
	config := clusterConfig(name, 1) + fmt.Sprintf(`
data %q "all" {
  depends_on = [%s.test]
}
`, vpcsType, clusterType)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					// The id the platform generated, which the cluster reports.
					resource.TestCheckResourceAttrPair(vpcsAddr, "vpcs.0.id", clusterType+".test", "vpc"),
					resource.TestCheckResourceAttr(vpcsAddr, "vpcs.0.owner_kind", "cluster"),
					resource.TestCheckResourceAttr(vpcsAddr, "vpcs.0.backend", "nico"),
					// The default binding is always reported, never an empty list.
					withVPCOf(clusterType+".test", func(vpc string) resource.TestCheckFunc {
						return resource.TestCheckResourceAttrWith(vpcsAddr, "vpcs.0.security_groups.0", isDefaultGroupOf(project, vpc))
					}),
				),
			},
		}),
	})
}

// A peering or binding names the cluster's VPC through `vpc`, which stays known
// while the cluster changes. Through a data source it would go unknown on every
// cluster change and replace the binding.
func TestAccClusterVPCSurvivesAClusterChange(t *testing.T) {
	t.Parallel()
	const name = "acc-vpc-stable"
	project := ownProject(t, "acc-vpc-survives")
	config := func(nodes int) string {
		return clusterConfig(name, nodes) + fmt.Sprintf(`
resource %q "test" {
  vpc             = %s.test.vpc
  security_groups = []
}
`, vpcBindingType, clusterType)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: config(1),
				Check:  resource.TestMatchResourceAttr(clusterType+".test", "vpc", generatedVPCID),
			},
			{
				Config: config(2),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(vpcBindingAddr, plancheck.ResourceActionNoop),
				}},
			},
		}),
	})
}

// adopt stops managing the resource at <type>.seed without destroying it and
// imports the same object as <type>.test.
func adopt(config, resourceType, importID string) string {
	return config + fmt.Sprintf(`
removed {
  from = %s.seed
  lifecycle { destroy = false }
}
import {
  to = %s.test
  id = %q
}
`, resourceType, resourceType, importID)
}

// An import has no configured value to keep, so the read records what the
// platform reports. `vlan_id = "auto"` comes back as `"auto"`, which matches,
// so the import plans no change at all, not a replacement or an update.
func TestAccNetworkImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-evpn"
	seed := strings.Replace(evpnConfig(name, "a"), `"test"`, `"seed"`, 1)
	adopted := adopt(evpnConfig(name, "a"), networkType, "us-texas-1/demo/"+name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopted,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id", "auto"),
					resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id_resolved", "auto"),
				),
			},
			{Config: evpnConfig(name, "a"), PlanOnly: true},
			// A named id is a replacement: nothing says the platform picked it.
			{
				Config:      strings.Replace(evpnConfig(name, "a"), `vlan_id      = "auto"`, `vlan_id      = "4002"`, 1),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile("Changing `evpn` would replace this network"),
			},
		},
	})
}

// On a platform that reports the VLAN it picked for `"auto"`, the import
// records that id, which `"auto"` is satisfied by, so it plans no change.
func TestAccNetworkImportOfAResolvedVLANDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-evpn-resolved"
	seed := strings.Replace(evpnConfig(name, vlanResolves), `"test"`, `"seed"`, 1)
	adopted := adopt(evpnConfig(name, vlanResolves), networkType, "us-texas-1/demo/"+name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopted,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckResourceAttr(networkAddr, "evpn.vlan_id", "4001"),
			},
			{Config: evpnConfig(name, vlanResolves), PlanOnly: true},
			// A named id other than the allocated one is still a replacement.
			{
				Config:      strings.Replace(evpnConfig(name, vlanResolves), `vlan_id      = "auto"`, `vlan_id      = "4002"`, 1),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile("Changing `evpn` would replace this network"),
			},
		},
	})
}

// The platform reports the PKey the create asked for, so an import records it
// and a configuration naming the same one plans no change.
func TestAccNetworkInfiniBandImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-ib"
	config := func(pkey string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
    %s
  }
}
`, networkType, name, pkey)
	}
	seed := strings.Replace(config(`pkey = "0x10"`), `"test"`, `"seed"`, 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopt(config(`pkey = "0x10"`), networkType, "us-texas-1/demo/"+name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(networkAddr, "infiniband.pkey", "0x10"),
					resource.TestCheckResourceAttr(networkAddr, "infiniband.pkey_allocated", "0x10"),
				),
			},
			{Config: config(`pkey = "0x10"`), PlanOnly: true},
			// A changed PKey is a real request.
			{
				Config: permitReplace(config(`pkey = "0x20"`), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

func TestAccNetworkClearsMetadata(t *testing.T) {
	t.Parallel()
	const name = "acc-clear"
	bare := fmt.Sprintf(`
resource %q "test" {
  id = %q
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}
`, networkType, name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: strings.Replace(bare, `id = `, `description = "temporary"
  display_name = "temporary"
  tags = { team = "ml" }
  id = `, 1)},
			{
				Config: bare,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(networkAddr, "display_name"),
					resource.TestCheckNoResourceAttr(networkAddr, "description"),
					resource.TestCheckNoResourceAttr(networkAddr, "tags.%"),
				),
			},
			{Config: bare, PlanOnly: true},
		},
	})
}

func clusterLocalSubnetConfig(network, name string) string {
	return strings.Replace(subnetConfig(network, name), "address-pools/tenant", "address-pools/cluster-local", 1)
}

// `allocate_gateway` is not in the response, and on a pool that is not routable
// an empty gateway fits either value, so the import cannot record it.
func TestAccSubnetImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const network, name = "acc-adopt-net", "acc-adopt-sub"
	config := clusterLocalSubnetConfig(network, name)
	seed := strings.Replace(config, `"test" {
  id               = "`+name, `"seed" {
  id               = "`+name, 1)
	adopted := adopt(config, subnetType, "us-texas-1/demo/"+network+"/"+name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: seed,
				Check:  resource.TestCheckNoResourceAttr(subnetType+".seed", "gateway"),
			},
			{
				Config: adopted,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A subnet imported while it's still `creating` plans an update that waits
// for it. Once that apply has seen it settle, the next plan is empty.
func TestAccSubnetImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	t.Parallel()
	const network, name = "acc-import-creating-sub-net", "acc-import-creating-sub"
	config := strings.Replace(clusterLocalSubnetConfig(network, name),
		`id               = "`+name+`"`,
		"id               = \""+name+"\"\n  display_name     = \""+createsSlowly+"\"", 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: evpnConfig(network, "acceptance")},
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/us-texas-1/projects/demo/networking/networks/"+network+"/subnets",
						fmt.Sprintf(`{"id":%q,"addressPool":"/v1/regions/us-texas-1/networking/address-pools/cluster-local","prefixLength":24,"allocateGateway":true,"excludeRanges":["10.0.0.10-10.0.0.20"],"displayName":%q}`,
							name, createsSlowly)); err != nil {
						t.Fatal(err)
					}
				},
				Config: config + fmt.Sprintf(`
import {
  to = %s
  id = "us-texas-1/demo/%s/%s"
}
`, subnetAddr, network, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.TestCheckResourceAttr(subnetAddr, "state", "active"),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A `timeouts` block is the one thing that changes without a subnet operation.
func TestAccSubnetTimeoutsChangeInPlace(t *testing.T) {
	t.Parallel()
	const network, name = "acc-timeouts-net", "acc-timeouts"
	base := subnetConfig(network, name)
	withTimeouts := strings.Replace(base, `exclude_ranges   = ["10.0.0.10-10.0.0.20"]`,
		`exclude_ranges   = ["10.0.0.10-10.0.0.20"]
  timeouts { create = "30m" }`, 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: base},
			{
				Config: withTimeouts,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{Config: withTimeouts, PlanOnly: true},
		},
	})
}

// An import that plans no change must not leave anything behind that later
// swallows a real change. A network made with no PKey holds none, so adding
// one asks for a network the platform doesn't have.
func TestAccNetworkChangeAfterQuietImportReplaces(t *testing.T) {
	t.Parallel()
	const name = "acc-quiet-ib"
	config := func(pkey string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
    %s
  }
}
`, networkType, name, pkey)
	}
	seed := strings.Replace(config(""), `"test"`, `"seed"`, 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopt(config(""), networkType, "us-texas-1/demo/"+name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
			},
			{Config: config(""), PlanOnly: true},
			{
				Config: permitReplace(config(`pkey = "0x20"`), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
				Check: resource.TestCheckResourceAttr(networkAddr, "infiniband.pkey_allocated", "0x20"),
			},
		},
	})
}

func ibUnsetFlagsConfig(name, extra string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id = %q
  %s
  infiniband = {
    partition = "training"
  }
}
`, networkType, name, extra)
}

// `index0` and `ip_over_ib` have no provider default, so a configuration that
// sets neither sends neither, and the fabric applies its own.
func TestAccNetworkInfiniBandSendsNoUnsetFlag(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-unset"
	config := ibUnsetFlagsConfig(name, "")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					func(*terraform.State) error {
						var n struct {
							Infiniband map[string]any `json:"infiniband"`
						}
						readStored(t, networkPath(map[string]string{"region": "us-texas-1", "project": "demo", "id": name}), &n)
						for _, flag := range []string{"index0", "ipOverIb"} {
							if v, ok := n.Infiniband[flag]; ok {
								return fmt.Errorf("the platform holds %s = %v, which the configuration never set", flag, v)
							}
						}
						return nil
					},
					resource.TestCheckResourceAttr(networkAddr, "infiniband.index0", "false"),
					resource.TestCheckNoResourceAttr(networkAddr, "infiniband.ip_over_ib"),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A flag set at create comes back from the platform, and an import keeps it.
func TestAccNetworkInfiniBandImportKeepsASetFlag(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-set"
	config := ibUnsetFlagsConfig(name, "")
	config = strings.Replace(config, `partition = "training"`, `partition = "training"
    ip_over_ib = true`, 1)
	seed := strings.Replace(config, `"test"`, `"seed"`, 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopt(config, networkType, "us-texas-1/demo/"+name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckResourceAttr(networkAddr, "infiniband.ip_over_ib", "true"),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A network made outside Terraform without `ipOverIb` reports none, and with
// `ip_over_ib` unset the import used to plan a refused replacement, to `false`.
func TestAccNetworkInfiniBandImportWithoutIPOverIB(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-console"
	config := func(extra string) string { return ibUnsetFlagsConfig(name, extra) }
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/us-texas-1/projects/demo/networking/networks",
						`{"id":"`+name+`","type":"infiniband","infiniband":{"partition":"training"}}`); err != nil {
						t.Fatal(err)
					}
					// The fake settles a network by being read, and one made
					// in the console has long settled by the time of an import.
					path := networkPath(map[string]string{"region": "us-texas-1", "project": "demo", "id": name})
					var n struct {
						State string `json:"state"`
					}
					for range 20 {
						if _, body, err := readFake(path); err != nil || json.Unmarshal(body, &n) != nil {
							t.Fatalf("reading %s: %v %s", path, err, body)
						}
						if n.State == "active" {
							return
						}
					}
					t.Fatalf("%s is still %q after 20 reads", name, n.State)
				},
				// No change, not a replacement: everything the import reads
				// matches the configuration.
				Config: config("") + fmt.Sprintf(`
import {
  to = %s
  id = "us-texas-1/demo/%s"
}
`, networkAddr, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckNoResourceAttr(networkAddr, "infiniband.ip_over_ib"),
			},
			{Config: config(""), PlanOnly: true},
			// Any other change leaves the network in place, and the null
			// `ip_over_ib` stays null rather than known after apply.
			{
				Config: config(`tags = { team = "ml" }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionUpdate),
					expectOnly(networkAddr, "tags", "tags_all"),
				}},
			},
		},
	})
}

func TestAccSubnetChangeAfterQuietImportReplaces(t *testing.T) {
	t.Parallel()
	const network, name = "acc-quiet-net", "acc-quiet-sub"
	config := subnetConfig(network, name)
	seed := strings.Replace(config, `"test" {
  id               = "`+name, `"seed" {
  id               = "`+name, 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: seed},
			{Config: adopt(config, subnetType, "us-texas-1/demo/"+network+"/"+name)},
			{Config: config, PlanOnly: true},
			{
				Config: permitReplace(strings.Replace(config, "allocate_gateway = true", "allocate_gateway = false", 1), subnetType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

// The contract accepts three spellings for the same addresses.
func TestAccSubnetExcludeRangesCompareAsAddresses(t *testing.T) {
	t.Parallel()
	const network, name = "acc-ranges-net", "acc-ranges"
	config := func(ranges string) string {
		return strings.Replace(subnetConfig(network, name),
			`exclude_ranges   = ["10.0.0.10-10.0.0.20"]`, `exclude_ranges   = [`+ranges+`]`, 1)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: config(`"10.0.0.4", "10.0.0.8-10.0.0.15"`)},
			{
				Config: config(`"10.0.0.4/32", "10.0.0.8/29"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
				}},
			},
			{
				Config: permitReplace(config(`"10.0.0.5"`), subnetType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

// The two waiter branches that no test could reach.
//
// Every four-set waiter in the provider has a `failed` branch and a
// `default: unknownStateError` branch, and both were dead code as far as any
// test was concerned: the fake only ever settled to `active`. The display-name
// markers exist so that a fake object can settle somewhere else, because
// nothing a client can legitimately send makes a platform fail on demand.
//
// Removing either branch from the waiter makes the matching case here hang
// until the step times out rather than fail fast, which is the behaviour the
// four-set rule was written to prevent.
func TestAccNetworkStopsOnAFailedOrUnrecognisedState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		marker string
		expect string
	}{
		{
			name:   "a failed network names the reason",
			marker: "fake-settles-failed",
			// The detail is part of the assertion: the state message and
			// reason go through `stateDetail`, which nothing exercised.
			expect: `(?s)reports the network as failed.*INVALID_CONFIGURATION`,
		},
		{
			name:   "an unrecognised state stops instead of waiting it out",
			marker: "fake-settles-unknown",
			expect: `(?s)reports the network as "quiescing".*does not\s+recognise`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config:      evpnConfig("acc-"+tt.marker, tt.marker),
					ExpectError: regexp.MustCompile(tt.expect),
				}},
			})
		})
	}
}

// A cluster-owned network cannot be managed, and used to say so only at apply.
//
// The import is clean and the first plan is clean, because nothing read
// `cluster_id`. The 409 arrived partway through the apply, and on a destroy
// that leaves the state entry behind for the next run to try again.
//
// The fake creates this network alongside the VPC, the way the cluster
// workflow does, so the object being adopted here is one no tenant created.
func TestAccNetworkRefusesToManageAClusterOwnedOne(t *testing.T) {
	t.Parallel()
	const cluster = "acc-owned-net"

	// Declared to match what the platform created, so that only the
	// ownership guard can fail the second step. The network's id is
	// generated, so it's found among the networks the cluster made, as a
	// configuration would find it.
	adoption := func(displayName string) string {
		return clusterConfig(cluster, 1) + fmt.Sprintf(`
data %q "all" {}

resource %q "adopted" {
  id           = one([for n in data.%s.all.networks : n.id if n.cluster_id == %s.test.uid])
  display_name = %q
  evpn = {
    service_type = "l2vpn"
    vlan_id      = "4002"
  }
  depends_on = [%s.test]
}
`, networksType, networkType, networksType, clusterType, displayName, clusterType)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				// The cluster alone: it is what brings the owned network into
				// being, and there is nothing yet to import from.
				Config: clusterConfig(cluster, 1),
			},
			{
				Config:       adoption("cluster network"),
				ResourceName: networkType + ".adopted",
				ImportState:  true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					network, _ := vpcNetwork(t, "demo", s.RootModule().Resources[clusterType+".test"].Primary.Attributes["vpc"])
					return "us-texas-1/demo/" + network, nil
				},
				ImportStatePersist: true,
				ImportStateVerify:  false,
			},
			// The platform leaves `dhcpEnabled` out of this network. Read as
			// null, it planned a replacement that the guard refused.
			{Config: adoption("cluster network"), PlanOnly: true},
			{
				Config:      adoption("renamed by the tenant"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`owned by the platform, not by the tenant`),
			},
		},
	})
}

func subnetWithoutRangesConfig(network, name, extra string) string {
	return evpnConfig(network, "acceptance") + fmt.Sprintf(`
resource %q "test" {
  id            = %q
  network       = %s.test.id
  address_pool  = "/v1/regions/us-texas-1/networking/address-pools/tenant"
  prefix_length = 24
  %s
}
`, subnetType, name, networkType, extra)
}

// With `exclude_ranges` left out it is computed, and a change to anything else
// must still plan rather than fail on the unknown list.
func TestAccSubnetWithoutRangesStillChanges(t *testing.T) {
	t.Parallel()
	const network, name = "acc-noranges-net", "acc-noranges"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: subnetWithoutRangesConfig(network, name, "")},
			{Config: subnetWithoutRangesConfig(network, name, ""), PlanOnly: true},
			{
				Config: subnetWithoutRangesConfig(network, name, `timeouts { create = "30m" }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
				}},
			},
		},
	})
}

// The contract caps a subnet prefix at /32, so /33 fails the plan, not the apply.
func TestAccSubnetPrefixPastThirtyTwoFailsThePlan(t *testing.T) {
	t.Parallel()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      strings.Replace(subnetWithoutRangesConfig("acc-p33-net", "acc-p33", ""), "prefix_length = 24", "prefix_length = 33", 1),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)prefix_length.*between 1 and 32`),
		}},
	})
}

// The tenant pool gives /16 to /28, so a /12 fails the plan with the pool's
// range, not the create.
func TestAccSubnetPrefixOutsideItsPoolFailsThePlan(t *testing.T) {
	t.Parallel()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      strings.Replace(subnetWithoutRangesConfig("acc-p12-net", "acc-p12", ""), "prefix_length = 24", "prefix_length = 12", 1),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)outside its address pool's range.*"tenant" gives subnets from /16 to\s+/28.*between 16 and 28`),
		}},
	})
}

// Each fabric block has its own replace rule, and on a switch one side of it is
// null: the block being dropped has no plan and the one being added has no state.
func TestAccNetworkFabricSwitchReplaces(t *testing.T) {
	t.Parallel()
	const name = "acc-switch"
	ib := fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
  }
}
`, networkType, name)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: evpnConfig(name, "acceptance")},
			{
				Config: permitReplace(ib, networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
				Check: resource.TestCheckResourceAttr(networkAddr, "type", "infiniband"),
			},
			{
				Config: permitReplace(evpnConfig(name, "acceptance"), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
				Check: resource.TestCheckResourceAttr(networkAddr, "type", "evpn"),
			},
		},
	})
}

// A fabric written the way a module would: the block from a variable, the
// other two null by condition. Under `terraform validate` all three are
// unknown, and the one-fabric rule has to wait for them.
func fabricFromVariableConfig(name, kind string) string {
	return fmt.Sprintf(`
variable "kind" {
  type    = string
  default = %q
}

variable "evpn" {
  type    = object({ service_type = string, vlan_id = string, mtu = number })
  default = { service_type = "l3vpn", vlan_id = "auto", mtu = 9000 }
}

resource %q "test" {
  id         = %q
  evpn       = var.kind == "ib" ? null : var.evpn
  infiniband = var.kind == "evpn" ? null : { partition = "training" }
}
`, kind, networkType, name)
}

func TestAccNetworkFabricFromAVariable(t *testing.T) {
	t.Parallel()
	const name = "acc-fabric-var"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: fabricFromVariableConfig(name, "evpn"),
				Check:  resource.TestCheckResourceAttr(networkAddr, "type", "evpn"),
			},
			{Config: fabricFromVariableConfig(name, "evpn"), PlanOnly: true},
		},
	})
}

func TestAccNetworkFabricFromAVariableStillRefusesTwo(t *testing.T) {
	t.Parallel()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config:      fabricFromVariableConfig("acc-fabric-two", "both"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`A network has one fabric, not several`),
		}},
	})
}

// A network imported while it's still `creating` plans an update that waits
// for it. Once that apply has seen it settle, the next plan is empty.
func TestAccNetworkImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, fabric string }{
		{"acc-import-creating-evpn", `"type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"4001"}`,
			`evpn = { service_type = "l3vpn", vlan_id = "4001" }`},
		{"acc-import-creating-auto", `"type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}`,
			`evpn = { service_type = "l3vpn", vlan_id = "auto" }`},
		{"acc-import-creating-ib", `"type":"infiniband","infiniband":{"partition":"training"}`,
			`infiniband = { partition = "training" }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config := fmt.Sprintf(`
resource %q "test" {
  id = %q
  %s
}
`, networkType, tc.name, tc.fabric)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(networkType, networkPath),
				Steps: []resource.TestStep{
					{
						PreConfig: func() {
							if err := postFake("/v1/regions/us-texas-1/projects/demo/networking/networks",
								`{"id":"`+tc.name+`",`+tc.body+`}`); err != nil {
								t.Fatal(err)
							}
						},
						Config: config + fmt.Sprintf(`
import {
  to = %s
  id = "us-texas-1/demo/%s"
}
`, networkAddr, tc.name),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionUpdate),
						}},
						Check: resource.TestCheckResourceAttr(networkAddr, "state", "active"),
					},
					{Config: config, PlanOnly: true},
				},
			})
		})
	}
}

// A configuration from before this provider interpolates the VLAN as a
// string, as the walkthroughs did. It has to keep planning, and a destroy has
// to go through, with what the platform reports for `"auto"`.
func TestAccNetworkVLANInterpolatesAsAString(t *testing.T) {
	t.Parallel()
	const name = "acc-vlan-string"
	config := evpnConfig(name, "acceptance") + fmt.Sprintf(`
data %q "read" {
  id         = %s.test.id
}

output "vlan" {
  value = "vlan-${%s.test.evpn.vlan_id_resolved}"
}

output "read_vlan" {
  value = "vlan-${data.%s.read.vlan_id}"
}
`, networkType, networkType, networkType, networkType)
	c := newCLIRun(t)
	c.write(config)
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the apply failed:\n%s", out)
	}
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Errorf("the plan after it exits %d, want 0:\n%s", code, out)
	}
	if out, code := c.runCode("plan", "-destroy", "-detailed-exitcode"); code == 1 {
		t.Errorf("the destroy plan failed:\n%s", out)
	}
	out, ok := c.run("output", "-raw", "vlan")
	if !ok || out != "vlan-auto" {
		t.Errorf("output vlan = %q, want vlan-auto", out)
	}
	if out, ok := c.run("destroy", "-auto-approve"); !ok {
		t.Errorf("the destroy failed:\n%s", out)
	}
}
