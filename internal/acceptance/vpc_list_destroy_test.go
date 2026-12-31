package acceptance

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// Core reads a configured data source during the preliminary refresh of a
// destroy. It sends the same read as in a normal plan, with no destroy flag.
func TestAccVPCList_FailureDuringDestroyRefresh(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it refuses only the VPC list")
	const name = "vpc-list-failure"
	c := newCLIRun(t)
	c.write(`
data "k0rdent_vpcs" "all" {}
resource "k0rdent_network" "test" {
  id          = "vpc-list-failure"
  description = join(", ", data.k0rdent_vpcs.all.ids)
  evpn        = { service_type = "l3vpn", mtu = 9000 }
}
`)
	vpcs := projectAPIPath("/networking/vpcs")
	var refused atomic.Int32
	var fail atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if !fail.Load() || resp.Request.Method != http.MethodGet || resp.Request.URL.Path != vpcs {
			return nil
		}
		refused.Add(1)
		return rewriteResponse(resp, http.StatusForbidden, map[string]any{"message": "test VPC list refused"})
	}, nil)
	c.must("apply", "-auto-approve")
	fail.Store(true)
	object := projectAPIPath("/networking/networks/" + name)
	uid := fakeUID(t, object)
	for _, args := range [][]string{{"plan"}, {"plan", "-destroy"}, {"destroy", "-auto-approve"}} {
		before := refused.Load()
		out, code := c.runCode(args...)
		if code != 1 || refused.Load() <= before {
			t.Fatalf("%v exited %d after %d refused lists:\n%s", args, code, refused.Load()-before, out)
		}
		mustSay(t, "failed VPC read", out, "403 Forbidden", "test VPC list refused")
		if got := fakeUID(t, object); got != uid {
			t.Fatalf("%v changed network UID to %q, want %q", args, got, uid)
		}
		t.Logf("%v exited %d after a refused GET %s", args, code, vpcs)
	}

	before := refused.Load()
	c.must("destroy", "-refresh=false", "-auto-approve")
	if got := refused.Load(); got != before {
		t.Errorf("destroy -refresh=false sent %d VPC list reads", got-before)
	}
	awaitFakeGone(t, object)
	t.Log("destroy -refresh=false exited 0 with no VPC list reads and deleted the network")
}
