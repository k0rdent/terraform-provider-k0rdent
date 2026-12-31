package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccSubnetPool_HeldSizeRefusesCreateAndKeepsDestroy(t *testing.T) {
	fakeOnly(t, "it changes the fake pool's prefix range")
	t.Parallel()
	const id = "acc-held-size"
	const summary = "The subnet's prefix_length is outside its address pool's range"
	c := newCLIRun(t)
	var narrowed atomic.Bool
	var creates atomic.Int32
	collection := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/" + id + "-net/subnets"
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, testSubnetPoolURI(), func(pool map[string]any) int {
			if narrowed.Load() {
				pool["minPrefixLength"] = 25
			}
			return http.StatusOK
		})
	}, func(w http.ResponseWriter, req *http.Request) bool {
		if narrowed.Load() && req.Method == http.MethodPost && req.URL.Path == collection {
			creates.Add(1)
			http.Error(w, "prefixLength 24 is outside the pool's range of 25 to 28", http.StatusUnprocessableEntity)
			return true
		}
		return false
	})
	config := strings.Replace(subnetConfig(id+"-net", id), "  address_pool", "  allow_replace    = true\n  address_pool", 1)
	c.write(config)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, collection+"/"+id)
	narrowed.Store(true)

	// An in-place update to the held subnet also gets a final plan during apply.
	// Order the two so the provider sees the held size before checking the create.
	edited := strings.Replace(config, "  prefix_length", "  timeouts { create = \"3m\" }\n  prefix_length", 1)
	pending := edited + fmt.Sprintf(`
resource %q "other" {
  id            = %q
  network       = %s.test.id
  address_pool  = %q
  prefix_length = 24
  depends_on    = [%s.test]
}
`, subnetType, id+"-other", networkType, testSubnetPoolURI(), subnetType)
	c.write(pending)
	mustSay(t, "the plan with a new subnet", c.must("plan"), "Warning: "+summary)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || creates.Load() != 0 {
		t.Errorf("the new subnet's apply exited %d and sent %d creates, want exit 1 and no creates:\n%s", code, creates.Load(), out)
	}
	mustSay(t, "the refused create", out, summary, "between 25 and 28", "`address_pool`", "No subnet create request was sent", "terraform apply")

	// A saved apply checks the create again in a fresh provider process.
	// That provider process hasn't refreshed the unchanged holder.
	creates.Store(0)
	mustSay(t, "the saved create plan", c.must("plan", "-out=create.tfplan"), "Warning: "+summary)
	out, code = c.runCode("apply", "create.tfplan")
	if code != 1 || creates.Load() != 0 {
		t.Errorf("the saved create plan exited %d and sent %d creates, want exit 1 and no creates:\n%s", code, creates.Load(), out)
	}
	mustSay(t, "the refused saved create", out, summary, "between 25 and 28", "`address_pool`")

	c.write(config)
	c.must("taint", subnetType+".test")
	unchanged := subnetWrites(t, id)
	mustSay(t, "the replacement plan", c.must("plan", "-out=replace.tfplan"), "Warning: "+summary)
	out, code = c.runCode("apply", "replace.tfplan")
	if code != 1 {
		t.Errorf("the tainted subnet's replacement exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the refused replacement", out, summary)
	unchanged("the refused tainted subnet replacement")
	if sent := creates.Load(); sent != 0 {
		t.Errorf("the refused applies sent %d subnet creates", sent)
	}
	if got := c.cliInstance(subnetType + ".test"); got.Attributes.UID != uid || got.Status != "tainted" {
		t.Errorf("the refused replacement left state %+v, want tainted subnet %s", got, uid)
	}

	c.write(pending)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}
