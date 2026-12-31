package acceptance

import (
	"fmt"
	"testing"
)

func TestAccNetworking_OmittedSubnetGatewayKnownAtPlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it uses the fake's address pool")
	c := newCLIRun(t)
	c.write(subnetWithoutRangesConfig("acc-gateway-plan-net", "acc-gateway-plan-sub", "") + fmt.Sprintf(`
resource "terraform_data" "counted" {
  count = %[1]s.gateway == null ? 0 : 1
  input = %[1]s.gateway
}

resource "terraform_data" "keyed" {
  for_each = %[1]s.gateway == null ? toset([]) : toset([%[1]s.gateway])
  input    = each.key
}
`, subnetAddr))
	c.destroyOnCleanup()
	mustSay(t, "the plan", c.must("plan", "-out=gateway.tfplan"), "2 to add, 0 to change, 0 to destroy")
	c.must("apply", "gateway.tfplan")
	requireNoChanges(t, c, "applying with the default gateway")
}
