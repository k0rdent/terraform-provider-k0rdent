package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

var (
	networkType = provider.ResourceName("network")
	subnetType  = provider.ResourceName("subnet")
	vpcsType    = provider.ResourceName("vpcs")
	networkAddr = networkType + ".test"
	subnetAddr  = subnetType + ".test"
	vpcsAddr    = "data." + vpcsType + ".all"
)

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
  address_pool     = "/v1/regions/`+accRegion+`/networking/address-pools/`+accAddressPool+`"
  prefix_length    = 24
  allocate_gateway = true
  exclude_ranges   = ["10.0.0.10-10.0.0.20"]
}
`, subnetType, name, networkType)
}

// The default fake echoes `auto`, so this fixture expects it in both VLAN
// attributes. The PlanOnly step checks that the echoed value leaves the next
// plan empty. A concrete VLAN readback is covered by the provider's test.
func TestAccNetworking_NetworkEVPN(t *testing.T) {
	t.Parallel()
	const name = "acc-fabric"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: evpnConfig(name, "acceptance"),
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(networkAddr, "id", name),
					recordTestCheckResourceAttr(networkAddr, "type", "evpn"),
					recordTestCheckResourceAttr(networkAddr, "state", "active"),
					recordTestCheckResourceAttr(networkAddr, "region", accRegion),
					recordTestCheckResourceAttr(networkAddr, "project", accProject),
					recordTestCheckResourceAttr(networkAddr, "evpn.vlan_id", "auto"),
					recordTestCheckResourceAttr(networkAddr, "evpn.vlan_id_resolved", "auto"),
				),
			},
			{
				Config:   evpnConfig(name, "acceptance"),
				PlanOnly: true,
			},
			{
				Config: evpnConfig(name, "renamed"), // in place: one of three mutable fields
				Check: recordTestCheckResourceAttr(
					networkAddr, "display_name", "renamed"),
			},
			{
				Config:            evpnConfig(name, "renamed"),
				ResourceName:      networkAddr,
				ImportState:       true,
				ImportStateId:     accRegion + "/" + accProject + "/" + name,
				ImportStateVerify: true,
			},
		},
	})
}

func TestAccNetworking_NetworkInfiniBand(t *testing.T) {
	t.Parallel()
	const name = "acc-ib"
	config := fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
  }
}
`, networkType, name)

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(networkAddr, "type", "infiniband"),
					// The API reports no PKey it wasn't sent.
					resource.TestCheckNoResourceAttr(networkAddr, "infiniband.pkey_allocated"),
				),
			},
			{
				Config:   config,
				PlanOnly: true,
			},
			// The network has no PKey, so setting one is a change.
			{
				Config: permitReplace(t, strings.Replace(config, `partition = "training"`, `partition = "training"
    pkey      = "0x20"`, 1), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

// isClusterVPC checks an attribute names the VPC a cluster owns.
func isClusterVPC(project, cluster string) func(string) error {
	return func(value string) error {
		vpc, err := clusterVPC(project, cluster)
		if err == nil && value != vpc {
			err = fmt.Errorf("got %q, wanted cluster %s's VPC, %s", value, cluster, vpc)
		}
		return err
	}
}

// A subnet is create-and-destroy only, so the lifecycle worth covering is the
// CIDR arriving late and `exclude_ranges` never coming back.
func TestAccNetworking_Subnet(t *testing.T) {
	t.Parallel()
	const network, name = "acc-subnet-net", "acc-pods"
	needsRoutablePool(t)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: subnetConfig(network, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					unknownAfterApply(subnetAddr, "gateway"),
					known(subnetAddr, "exclude_ranges", knownvalue.ListExact([]knownvalue.Check{knownvalue.StringExact("10.0.0.10-10.0.0.20")})),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(subnetAddr, "id", name),
					recordTestCheckResourceAttr(subnetAddr, "state", "active"),
					recordTestCheckResourceAttrSet(subnetAddr, "cidr"),
					recordTestCheckResourceAttrSet(subnetAddr, "gateway"),
					recordTestCheckResourceAttr(subnetAddr, "exclude_ranges.0", "10.0.0.10-10.0.0.20"),
				),
			},
			{
				Config:   strings.Replace(subnetConfig(network, name), "  exclude_ranges   = [\"10.0.0.10-10.0.0.20\"]\n", "", 1),
				PlanOnly: true,
			},
			{
				Config:            subnetConfig(network, name),
				ResourceName:      subnetAddr,
				ImportState:       true,
				ImportStateId:     accRegion + "/" + accProject + "/" + network + "/" + name,
				ImportStateVerify: true,
			},
		},
	})
}

// The platform answers an unset `displayName` or `description` as "", not by
// leaving it out. To a configuration that never set either, that has to stay
// null, or the first apply fails as an inconsistent result and taints a subnet
// that exists.
func TestAccNetworking_SubnetWithoutMetadataStaysNull(t *testing.T) {
	t.Parallel()
	const network, name = "acc-nometa-net", "acc-nometa"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: subnetWithoutRangesConfig(network, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					known(subnetAddr, "ip_version", knownvalue.StringExact("IPV4")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(subnetAddr, "ip_version", "IPV4"),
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
func TestAccNetworking_VPCsDataSource(t *testing.T) {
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

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttrPair(vpcsAddr, "vpcs.0.id", clusterAddr, "vpc"),
					recordTestCheckResourceAttr(vpcsAddr, "vpcs.0.owner_kind", "cluster"),
					recordTestCheckResourceAttr(vpcsAddr, "vpcs.0.backend", "nico"),
					// The default binding is always reported, never an empty list.
					recordTestCheckResourceAttrWith(vpcsAddr, "vpcs.0.security_groups.0", isDefaultGroupOfCluster(project, name)),
				),
			},
		}),
	})
}

// A peering or binding names the cluster's VPC through `vpc`, which stays known
// while the cluster changes. Through a data source it would go unknown on every
// cluster change and replace the binding.
func TestAccNetworking_ClusterVPCSurvivesAClusterChange(t *testing.T) {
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
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: stepsInProject(project, []resource.TestStep{
			{
				Config: config(poolStart(1)),
				Check:  recordTestCheckResourceAttrWith(clusterType+".test", "vpc", isClusterVPC(project, name)),
			},
			{
				Config: config(poolStart(1) + 1),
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
// platform reports. The default fake echoes `auto`, which satisfies the
// configured value, so this import plans no change at all, not a replacement or
// an update.
func TestAccNetworking_NetworkImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-evpn"
	seed := strings.Replace(evpnConfig(name, "a"), `"test"`, `"seed"`, 1)
	adopted := adopt(evpnConfig(name, "a"), networkType, accRegion+"/"+accProject+"/"+name)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopted,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: recordTestCheckResourceAttr(networkAddr, "evpn.vlan_id", "auto"),
			},
			{Config: evpnConfig(name, "a"), PlanOnly: true},
			// A named id other than the allocated one is still a replacement.
			{
				Config:      strings.Replace(evpnConfig(name, "a"), `vlan_id      = "auto"`, `vlan_id      = "4002"`, 1),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile("Changing `evpn` would replace this network"),
			},
		},
	})
}

// An import can't recover the PKey that was asked for, so the first apply
// records the configured one when the platform reports it.
func TestAccNetworking_NetworkInfiniBandImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-ib"
	config := func(pkey string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
    pkey      = %q
  }
}
`, networkType, name, pkey)
	}
	seed := strings.Replace(config("0x10"), `"test"`, `"seed"`, 1)
	replacement := permitReplace(t, config("0x20"), networkType)
	replacement = string(hclwrite.Format([]byte(replacement)))
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopt(config("0x10"), networkType, accRegion+"/"+accProject+"/"+name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					recordTestCheckResourceAttr(networkAddr, "infiniband.pkey", "0x10"),
					recordTestCheckResourceAttr(networkAddr, "infiniband.pkey_allocated", "0x10"),
				),
			},
			{Config: config("0x10"), PlanOnly: true},
			// Once recorded, a changed PKey is a real request again.
			{
				Config: replacement,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

func TestAccNetworking_NetworkClearsMetadata(t *testing.T) {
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
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: strings.Replace(bare, `id = `, `description  = "temporary"
  display_name = "temporary"
  tags         = { team = "ml" }
  id           = `, 1)},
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
	return strings.Replace(subnetConfig(network, name), "address-pools/"+accAddressPool, "address-pools/cluster-local", 1)
}

// `allocate_gateway` is not in the response, and on a pool that is not routable
// an empty gateway fits either value, so the import cannot record it.
func TestAccNetworking_SubnetImportDoesNotReplace(t *testing.T) {
	t.Parallel()
	const network, name = "acc-adopt-net", "acc-adopt-sub"
	config := clusterLocalSubnetConfig(network, name)
	seed := strings.Replace(config, `"test" {
  id               = "`+name, `"seed" {
  id               = "`+name, 1)
	adopted := adopt(config, subnetType, accRegion+"/"+accProject+"/"+network+"/"+name)
	accTest(t, resource.TestCase{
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
func TestAccNetworking_SubnetImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	t.Parallel()
	const network, name = "acc-import-creating-sub-net", "acc-import-creating-sub"
	config := strings.Replace(clusterLocalSubnetConfig(network, name),
		`id               = "`+name+`"`,
		"id               = \""+name+"\"\n  display_name     = \""+createsSlowly+"\"", 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: evpnConfig(network, "acceptance")},
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/networks/"+network+"/subnets",
						fmt.Sprintf(`{"id":%q,"addressPool":"/v1/regions/`+accRegion+`/networking/address-pools/cluster-local","prefixLength":24,"allocateGateway":true,"excludeRanges":["10.0.0.10-10.0.0.20"],"displayName":%q}`,
							name, createsSlowly)); err != nil {
						t.Fatal(err)
					}
				},
				Config: config + fmt.Sprintf(`
import {
  to = %s
  id = "`+accRegion+`/`+accProject+`/%s/%s"
}
`, subnetAddr, network, name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
					unknownAfterApply(subnetAddr, "ip_version"),
				}},
				Check: recordTestCheckResourceAttr(subnetAddr, "state", "active"),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A `timeouts` block is the one thing that changes without a subnet operation.
func TestAccNetworking_SubnetTimeoutsChangeInPlace(t *testing.T) {
	t.Parallel()
	const network, name = "acc-timeouts-net", "acc-timeouts"
	base := subnetConfig(network, name)
	withTimeouts := strings.Replace(base, `exclude_ranges   = ["10.0.0.10-10.0.0.20"]`,
		`exclude_ranges   = ["10.0.0.10-10.0.0.20"]
  timeouts { create = "30m" }`, 1)
	accTest(t, resource.TestCase{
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
// swallows a real change.
func TestAccNetworking_NetworkChangeAfterQuietImportReplaces(t *testing.T) {
	t.Parallel()
	const name = "acc-quiet-ib"
	config := func(pkey string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
%s  }
}
`, networkType, name, pkey)
	}
	seed := strings.Replace(config(""), `"test"`, `"seed"`, 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{Config: adopt(config(""), networkType, accRegion+"/"+accProject+"/"+name)},
			{Config: config(""), PlanOnly: true},
			{
				Config: permitReplace(t, config("    pkey      = \"0x20\"\n"), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

func infiniBandFlagsConfig(name, attributes, flags string) string {
	config := fmt.Sprintf(`
resource %q "test" {
  id = %q
%s  infiniband = {
    partition = "training"
%s  }
}
`, networkType, name, attributes, flags)
	return string(hclwrite.Format([]byte(config)))
}

// `index0` and `ip_over_ib` have no provider default, so a configuration that
// sets neither sends neither, and the fabric applies its own.
func TestAccNetworking_NetworkInfiniBandSendsNoUnsetFlag(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-unset"
	config := infiniBandFlagsConfig(name, "", "")
	accTest(t, resource.TestCase{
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
						readStored(t, networkPath(map[string]string{"region": accRegion, "project": accProject, "id": name}), &n)
						for _, flag := range []string{"index0", "ipOverIb"} {
							if v, ok := n.Infiniband[flag]; ok {
								return fmt.Errorf("the platform holds %s = %v, which the configuration never set", flag, v)
							}
						}
						return nil
					},
					recordTestCheckResourceAttr(networkAddr, "infiniband.index0", "false"),
					resource.TestCheckNoResourceAttr(networkAddr, "infiniband.ip_over_ib"),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A flag set at create comes back from the platform, and an import keeps it.
func TestAccNetworking_NetworkInfiniBandImportKeepsASetFlag(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-set"
	config := infiniBandFlagsConfig(name, "", "    ip_over_ib = true\n")
	seed := strings.Replace(config, `"test"`, `"seed"`, 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: seed},
			{
				Config: adopt(config, networkType, accRegion+"/"+accProject+"/"+name),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionNoop),
				}},
				Check: recordTestCheckResourceAttr(networkAddr, "infiniband.ip_over_ib", "true"),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// A network made outside Terraform without `ipOverIb` reports none, and with
// `ip_over_ib` unset the import used to plan a refused replacement, to `false`.
func TestAccNetworking_NetworkInfiniBandImportWithoutIPOverIB(t *testing.T) {
	t.Parallel()
	const name = "acc-ib-console"
	config := func(attributes string) string { return infiniBandFlagsConfig(name, attributes, "") }
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/networks",
						`{"id":"`+name+`","type":"infiniband","infiniband":{"partition":"training"}}`); err != nil {
						t.Fatal(err)
					}
					// The fake settles a network by being read, and one made
					// in the console has long settled by the time of an import.
					path := networkPath(map[string]string{"region": accRegion, "project": accProject, "id": name})
					var n struct {
						State string `json:"state"`
					}
					var delay time.Duration
					if realAPI {
						delay = 3 * time.Second
					}
					if testwait.Retry(t.Context(), 20, delay, func(_ int) (bool, time.Duration) {
						if _, body, err := readFake(path); err != nil || json.Unmarshal(body, &n) != nil {
							t.Fatalf("reading %s: %v %s", path, err, body)
						}
						return n.State == "active", delay
					}) {
						return
					}
					t.Fatalf("%s is still %q after 20 reads", name, n.State)
				},
				// The import changes nothing, and plans no replacement.
				Config: config("") + fmt.Sprintf(`
import {
  to = %s
  id = "`+accRegion+`/`+accProject+`/%s"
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
				Config: config("  tags = { team = \"ml\" }\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionUpdate),
					expectOnly(networkAddr, "tags", "tags_all"),
				}},
			},
		},
	})
}

func TestAccNetworking_SubnetChangeAfterQuietImportReplaces(t *testing.T) {
	t.Parallel()
	const network, name = "acc-quiet-net", "acc-quiet-sub"
	config := subnetConfig(network, name)
	seed := strings.Replace(config, `"test" {
  id               = "`+name, `"seed" {
  id               = "`+name, 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: seed},
			{Config: adopt(config, subnetType, accRegion+"/"+accProject+"/"+network+"/"+name)},
			{Config: config, PlanOnly: true},
			{
				Config: permitReplace(t, strings.Replace(config, "allocate_gateway = true", "allocate_gateway = false", 1), subnetType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionReplace),
				}},
			},
		},
	})
}

// The contract accepts three spellings for the same addresses.
func TestAccNetworking_SubnetExcludeRangesCompareAsAddresses(t *testing.T) {
	t.Parallel()
	const network, name = "acc-ranges-net", "acc-ranges"
	config := func(ranges string) string {
		return strings.Replace(subnetConfig(network, name),
			`exclude_ranges   = ["10.0.0.10-10.0.0.20"]`, `exclude_ranges   = [`+ranges+`]`, 1)
	}
	accTest(t, resource.TestCase{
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
				Config: permitReplace(t, config(`"10.0.0.5"`), subnetType),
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
func TestAccNetworking_NetworkStopsOnAFailedOrUnrecognisedState(t *testing.T) {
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
			accTest(t, resource.TestCase{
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
func TestAccNetworking_NetworkRefusesToManageAClusterOwnedOne(t *testing.T) {
	t.Parallel()
	const cluster = "acc-owned-net"
	owned := "vpc-" + cluster + "-net"

	// Declared to match what the platform created, so that only the
	// ownership guard can fail the second step.
	adoption := func(displayName string) string {
		return clusterConfig(cluster, 1) + fmt.Sprintf(`
resource %q "adopted" {
  id           = %q
  display_name = %q
  evpn = {
    service_type = "l2vpn"
    vlan_id      = "4002"
  }
  depends_on = [%s.test]
}
`, networkType, owned, displayName, clusterType)
	}

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				// The cluster alone: it is what brings the owned network into
				// being, and there is nothing yet to import from.
				Config: clusterConfig(cluster, 1),
			},
			{
				Config:             adoption("cluster network"),
				ResourceName:       networkType + ".adopted",
				ImportState:        true,
				ImportStateId:      accRegion + "/" + accProject + "/" + owned,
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
	config := fmt.Sprintf(`
resource %q "test" {
  id            = %q
  network       = %s.test.id
  address_pool  = "/v1/regions/`+accRegion+`/networking/address-pools/`+accAddressPool+`"
  prefix_length = 24
  %s
}
`, subnetType, name, networkType, extra)
	return evpnConfig(network, "acceptance") + string(hclwrite.Format([]byte(config)))
}

func TestAccNetworking_SubnetMissingParentNamesTheScopedLookup(t *testing.T) {
	fakeOnly(t, "it checks the fake's request id as well as the platform diagnostic")
	t.Parallel()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
resource %q "test" {
  id            = "acc-subnet-missing-parent"
  network       = "acc-missing-subnet-network"
  address_pool  = "/v1/regions/`+accRegion+`/networking/address-pools/`+accAddressPool+`"
  prefix_length = 24
}
`, subnetType),
			ExpectError: regexp.MustCompile(`(?s)not found: network "acc-missing-subnet-network".*Check that .network. names a tenant network.*k0rdent_network.*data source.*Request id: fake-request-id`),
		}},
	})
}

// With `exclude_ranges` left out it is computed, and a change to anything else
// must still plan rather than fail on the unknown list.
func TestAccNetworking_SubnetWithoutRangesStillChanges(t *testing.T) {
	t.Parallel()
	const network, name = "acc-noranges-net", "acc-noranges"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: subnetWithoutRangesConfig(network, name, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					known(subnetAddr, "cluster_id", knownvalue.Null()),
					known(subnetAddr, "exclude_ranges", knownvalue.Null()),
					known(subnetAddr, "gateway", knownvalue.Null()),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(subnetAddr, "cluster_id"),
					observeField(subnetAddr, "exclude_ranges", resource.TestCheckNoResourceAttr(subnetAddr, "exclude_ranges.#")),
					resource.TestCheckNoResourceAttr(subnetAddr, "gateway"),
				),
			},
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

func TestAccNetworking_SubnetMalformedExcludeRangeFailsThePlan(t *testing.T) {
	t.Parallel()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: strings.Replace(subnetConfig("acc-bad-range-net", "acc-bad-range"),
				`"10.0.0.10-10.0.0.20"`, `"10.0.0.300"`, 1),
			PlanOnly: true,
			ExpectError: regexp.MustCompile(`(?s)Not an exclude range.*exclude_ranges.*"10\.0\.0\.300".*` +
				`10\.0\.0\.4.*10\.0\.0\.0/29.*10\.0\.0\.10-10\.0\.0\.20`),
		}},
	})
}

// The contract caps a subnet prefix at /32, so /33 fails the plan, not the apply.
func TestAccNetworking_SubnetPrefixPastThirtyTwoFailsThePlan(t *testing.T) {
	t.Parallel()
	accTest(t, resource.TestCase{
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
func TestAccNetworking_SubnetPrefixOutsideItsPoolFailsThePlan(t *testing.T) {
	fakeOnly(t, "it expects the fake's address pool and its prefix range in the error")
	t.Parallel()
	accTest(t, resource.TestCase{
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
func TestAccNetworking_NetworkFabricSwitchReplaces(t *testing.T) {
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

	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: evpnConfig(name, "acceptance")},
			{
				Config: permitReplace(t, ib, networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
				Check: recordTestCheckResourceAttr(networkAddr, "type", "infiniband"),
			},
			{
				Config: permitReplace(t, evpnConfig(name, "acceptance"), networkType),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionReplace),
				}},
				Check: recordTestCheckResourceAttr(networkAddr, "type", "evpn"),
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

func TestAccNetworking_NetworkFabricFromAVariable(t *testing.T) {
	t.Parallel()
	const name = "acc-fabric-var"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: fabricFromVariableConfig(name, "evpn"),
				Check:  recordTestCheckResourceAttr(networkAddr, "type", "evpn"),
			},
			{Config: fabricFromVariableConfig(name, "evpn"), PlanOnly: true},
		},
	})
}

func TestAccNetworking_NetworkFabricFromAVariableStillRefusesTwo(t *testing.T) {
	t.Parallel()
	accTest(t, resource.TestCase{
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
func TestAccNetworking_NetworkImportedWhileCreatingPlansCleanAfterApply(t *testing.T) {
	fakeOnly(t, "it imports a network while the fake holds it creating")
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
			config = string(hclwrite.Format([]byte(config)))
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				CheckDestroy:             checkGone(networkType, networkPath),
				Steps: []resource.TestStep{
					{
						PreConfig: func() {
							if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/networking/networks",
								`{"id":"`+tc.name+`",`+tc.body+`}`); err != nil {
								t.Fatal(err)
							}
						},
						Config: config + fmt.Sprintf(`
import {
  to = %s
  id = "`+accRegion+`/`+accProject+`/%s"
}
`, networkAddr, tc.name),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(networkAddr, plancheck.ResourceActionUpdate),
						}},
						Check: recordTestCheckResourceAttr(networkAddr, "state", "active"),
					},
					{Config: config, PlanOnly: true},
				},
			})
		})
	}
}

// Even on a non-routable pool, dropping a recorded true plans to reset it
// to false. Apply must refuse the change before deleting the subnet.
func TestAccNetworking_SubnetGatewayRemoval(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const network, name = "acc-no-gateway-net", "acc-no-gateway"
	config := clusterLocalSubnetConfig(network, name)
	c := newCLIRun(t)
	c.write(config)
	c.destroyOnCleanup()
	t.Cleanup(func() { c.write(config) })
	c.must("apply", "-auto-approve")
	uid := c.heldUID(subnetAddr)
	deletes := countRequests(t, http.MethodDelete, projectAPIPath("/networking/networks/"+network+"/subnets/"+name))
	withoutGateway := strings.Replace(config, "  allocate_gateway = true\n", "", 1)
	c.write(string(hclwrite.Format([]byte(withoutGateway))))
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("wanted a plan showing the gateway change, got exit %d:\n%s", code, out)
	}
	mustSay(t, "the plan", out, "allocate_gateway", "true -> false", "Apply refuses to remove the omitted setting", "allow_replace = true")
	c.step("the apply refuses to remove the gateway", 1, "The omitted setting needs a replacement", "apply", "-auto-approve")
	deletes(0)
	if got := c.heldUID(subnetAddr); uid == "" || got != uid {
		t.Fatalf("the refusal changed the subnet row from %q to %q", uid, got)
	}
	c.must("destroy", "-auto-approve")
	deletes(1)
}

func TestAccNetworking_SubnetPoolSpelling(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	config := subnetConfig("acc-pool-spelling-net", "acc-pool-spelling")
	legacy := strings.Replace(config, "/networking/address-pools/", "/compute/address-pools/", 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: config},
			{Config: legacy, ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
			}}},
			{Config: config, ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
			}}},
			{Config: config, PlanOnly: true},
		},
	})
}
