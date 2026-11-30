package acceptance

import (
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// The platform sets a subnet's gateway only when its address pool is routable,
// so `allocate_gateway = true` on a pool that isn't does nothing, and the plan
// says so before the create rather than leaving `gateway` null without a word.
// On a routable pool the same configuration plans without the warning.
func TestAccSubnetGatewayOnAPoolThatIsNotRoutableWarns(t *testing.T) {
	t.Parallel()
	const warning = "The subnet's address pool isn't routable"
	for _, tc := range []struct {
		name, pool string
		warns      bool
	}{
		{"not routable", "cluster-local", true},
		{"routable", "tenant", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(strings.Replace(subnetConfig("acc-gw-net", "acc-gw-sub"),
				"address-pools/tenant", "address-pools/"+tc.pool, 1))
			out, ok := c.run("plan")
			if !ok {
				t.Fatalf("the plan failed:\n%s", out)
			}
			if got := countSaid(out, warning); got != map[bool]int{true: 1, false: 0}[tc.warns] {
				t.Errorf("the plan on pool %s says %q %d times:\n%s", tc.pool, warning, got, out)
			}
			if tc.warns {
				mustSay(t, "the plan", out, `Address pool "cluster-local" reports `+"`routable = false`",
					"expect `gateway` to stay null", "Before the subnet is created", "keeps working as it is")
			}
		})
	}
}

// The platform takes a subnet's address pool only as the pool's URI, in the
// subnet's own region, and refuses anything else at create, so the plan does.
func TestAccSubnetAddressPoolMustBeAURIInItsRegion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, pool string
		want       *regexp.Regexp
	}{
		{"bare id", "tenant", regexp.MustCompile(`(?s)address_pool isn't an address pool's URI.*"tenant" isn't the URI`)},
		{"another region", "/v1/regions/eu-west-1/networking/address-pools/tenant",
			regexp.MustCompile(`(?s)The subnet's address pool is in another region.*"eu-west-1"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config: strings.Replace(subnetConfig("acc-pool-uri-net", "acc-pool-uri"),
						"/v1/regions/us-texas-1/networking/address-pools/tenant", tc.pool, 1),
					PlanOnly:    true,
					ExpectError: tc.want,
				}},
			})
		})
	}
}

// The platform takes a pool's URI under compute/ as well as networking/, and
// both name the same pool. A subnet made with the older form plans clean, and
// moving to the other form for the same pool records it in place rather than
// replacing the subnet.
func TestAccSubnetAddressPoolComputeAlias(t *testing.T) {
	t.Parallel()
	const network, name = "acc-pool-alias-net", "acc-pool-alias"
	networking := subnetConfig(network, name)
	compute := strings.Replace(networking, "/networking/address-pools/tenant", "/compute/address-pools/tenant", 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{
				Config: compute,
				Check: resource.TestCheckResourceAttr(subnetAddr, "address_pool",
					"/v1/regions/us-texas-1/compute/address-pools/tenant"),
			},
			{Config: compute, PlanOnly: true},
			{
				Config: networking,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(subnetAddr, plancheck.ResourceActionUpdate),
					expectOnly(subnetAddr, "address_pool"),
				}},
			},
			{Config: networking, PlanOnly: true},
		},
	})
}

// An import can't tell what allocate_gateway was on a pool that isn't
// routable, so a configuration saying true records it in place. That record
// is the flag being set on the subnet in state, so the plan warns, and it
// still doesn't replace the subnet.
func TestAccSubnetGatewayRecordedAfterAnImportWarns(t *testing.T) {
	t.Parallel()
	const network, name = "acc-gw-import-net", "acc-gw-import"
	config := clusterLocalSubnetConfig(network, name)
	seed := strings.Replace(config, `"test" {
  id               = "`+name, `"seed" {
  id               = "`+name, 1)
	c := newCLIRun(t)
	c.write(seed)
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the seed failed:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("the destroy failed:\n%s", out)
		}
	})
	c.write(adopt(config, subnetType, "us-texas-1/demo/"+network+"/"+name))
	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the import plan failed:\n%s", out)
	}
	mustSay(t, "the import plan", out, "The subnet's address pool isn't routable",
		"1 to import, 0 to add, 1 to change, 0 to destroy")
}
