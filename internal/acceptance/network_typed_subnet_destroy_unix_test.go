//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccNetwork_TypedSubnetFirstDestroy(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it checks the order of deletes against the fake")
	const id = "acc-network-typed-subnet"
	c := newCLIRun(t)
	c.write(strings.Replace(networkWithSubnet(id), networkType+".n.id", `"`+id+`"`, 1) + `
resource "terraform_data" "after_subnet" {
  input = ` + subnetType + `.s.id
  provisioner "local-exec" {
    when    = destroy
    command = "sleep 2"
  }
}
`)
	path := projectAPIPath("/networking/networks/" + id)
	var firstConflict atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodDelete && resp.Request.URL.Path == path && resp.StatusCode == http.StatusConflict {
			firstConflict.Store(true)
		}
		return nil
	}, nil)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve", "-target="+networkType+".n")
	c.must("apply", "-auto-approve")
	out, code := c.runCode("destroy", "-auto-approve")
	if !firstConflict.Load() {
		t.Fatalf("the first network delete did not meet a live subnet:\n%s", out)
	}
	if code != 0 {
		// A second run removes the network after the remaining subnet is gone.
		t.Errorf("first destroy exited %d after the network refused its delete:\n%s", code, out)
		c.must("destroy", "-auto-approve")
	}
	requireNoManagedState(t, c)
	requireGoneFromFake(t, path)
}
