package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccSubnetPool_PlanRejectsBareID(t *testing.T) {
	fakeOnly(t, "it checks pool validation against the fake")
	t.Parallel()
	c := newCLIRun(t)
	config := strings.Replace(subnetConfig("acc-pool-plan-net", "acc-pool-plan-sub"),
		"  address_pool", "  allow_replace = true\n  address_pool", 1)
	for _, stage := range []string{"create", "change"} {
		t.Run(stage, func(t *testing.T) {
			bare := accAddressPool
			if stage == "change" {
				bare = "cluster-local"
			}
			c.write(strings.Replace(config, fmt.Sprintf("%q", testSubnetPoolURI()), fmt.Sprintf("%q", bare), 1))
			out, code := c.runCode("plan")
			if code != 1 {
				t.Errorf("%s plan exited %d, want 1:\n%s", stage, code, out)
			}
			mustSay(t, stage+" plan", out, "Invalid address_pool URI", "self_link", "k0rdent_address_pool", "k0rdent_address_pools")
		})
		if stage == "create" {
			c.write(config)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
		}
	}
	c.write(config)
	requireNoChanges(t, c, "refusing the pool change")
}

func TestAccSubnetPool_PlanWarnsAboutAMissingPool(t *testing.T) {
	fakeOnly(t, "it names a pool the fake doesn't have")
	t.Parallel()
	const summary = "The subnet's address pool doesn't exist"
	const network, subnet = "acc-no-pool-net", "acc-no-pool-sub"
	c := newCLIRun(t)
	config := strings.Replace(subnetConfig(network, subnet), "  address_pool", "  allow_replace = true\n  address_pool", 1)
	missing := strings.Replace(config, testSubnetPoolURI(), "/v1/regions/"+accRegion+"/networking/address-pools/zz-none", 1)
	c.write(missing)
	mustSay(t, "the first plan", c.must("plan"), summary, "zz-none")

	c.write(config)
	c.destroyOnCleanup()
	if out := c.must("apply", "-auto-approve"); strings.Contains(out, summary) {
		t.Errorf("a pool that exists gets the warning:\n%s", out)
	}
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/" + network + "/subnets/" + subnet
	uid := fakeUID(t, path)

	c.write(missing)
	mustSay(t, "the plan of a replacement", c.must("plan"), summary)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || fakeUID(t, path) != uid {
		t.Errorf("the apply exited %d and the subnet's UID was %s:\n%s", code, uid, out)
	}

	c.must("taint", subnetType+".test")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func TestAccSubnetPool_PlanAndDestroyKeepLegacyID(t *testing.T) {
	fakeOnly(t, "it installs legacy subnet state against the fake")
	t.Parallel()
	c := newCLIRun(t)
	config := subnetConfig("acc-legacy-pool-net", "acc-legacy-pool-sub")
	c.write(config)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uri, bare := fmt.Sprintf("%q", testSubnetPoolURI()), fmt.Sprintf("%q", accAddressPool)
	rewriteState(t, c, `"address_pool": `+uri, `"address_pool": `+bare)
	c.write(strings.Replace(config, uri, bare, 1))
	requireNoChanges(t, c, "loading the legacy pool ID")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func testSubnetPoolURI() string {
	return "/v1/regions/" + accRegion + "/networking/address-pools/" + accAddressPool
}
