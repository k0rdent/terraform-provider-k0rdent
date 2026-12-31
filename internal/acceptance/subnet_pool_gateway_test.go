package acceptance

import (
	"strings"
	"testing"
)

func TestAccSubnetPool_WarnsAboutGatewayOnNonRoutablePool(t *testing.T) {
	fakeOnly(t, "it uses the fake's non-routable pool")
	t.Parallel()
	const warning = "Warning: The subnet's address pool doesn't allocate gateways"
	c := newCLIRun(t)
	config := subnetWithoutRangesConfig("acc-pool-gateway-net", "acc-pool-gateway-sub", "  allocate_gateway = true\n  allow_replace = true\n")
	c.write(config)
	mustNotSay(t, "a routable pool", c.must("plan"), warning)

	config = strings.Replace(config, testSubnetPoolURI(), "/v1/regions/"+accRegion+"/networking/address-pools/cluster-local", 1)
	c.write(config)
	mustSay(t, "a non-routable pool", c.must("plan"), warning, "cluster-local", "`allocate_gateway`", "no gateway")

	c.write(strings.Replace(config, "= 24", "= terraform_data.subnet_size.output", 1) + `
resource "terraform_data" "subnet_size" {
  input = 24
}
`)
	mustSay(t, "a known pool with an unknown size", c.must("plan"), warning)

	c.write(strings.Replace(config, "allocate_gateway = true", "allocate_gateway = false", 1))
	c.destroyOnCleanup()
	mustNotSay(t, "no gateway requested", c.must("apply", "-auto-approve"), warning)
	c.write(config)
	mustSay(t, "requesting a gateway on the same pool", c.must("plan"), warning)
	c.must("apply", "-auto-approve")
	requireNoChanges(t, c, "applying the gateway request")
}
