package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccInstanceGroup_ReplacementWithoutPoolsStillRefusesExchange(t *testing.T) {
	t.Parallel()
	c, api, _, owner := newOwnFakeRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	const a, b = "acc-group-exchange-a", "acc-group-exchange-b"
	addrA, addrB := instanceGroupType+".a", instanceGroupType+".b"
	block := func(label, id, extra string) string {
		return fmt.Sprintf("resource %q %q {\n  id = %q\n  cluster_type = %q\n%s\n}\n", instanceGroupType, label, id, clusterTypeRef, extra)
	}
	const pools = "  node_pool = { gpu-workers = { size = 2 } }\n"
	initial := block("a", a, pools) + block("b", b, pools)
	c.write(initial)
	c.must("apply", "-auto-approve")
	uidA := c.cliInstance(addrA).Attributes.UID
	uidB := c.cliInstance(addrB).Attributes.UID
	c.must("taint", addrA)
	const allow = "  allow_replace = true\n  "
	c.write(block("a", b, pools+allow+adoptLine(uidB)) + block("b", a, allow+adoptLine(uidA)))
	out, code := c.runCode("plan", "-refresh=false", "-out=swap.tfplan")
	if code == 0 {
		applied, exit := c.runCode("apply", "swap.tfplan")
		t.Errorf("the exchange plan was accepted. Applying it exited %d and left state %v:\n%s\n%s", exit, c.heldRows(), out, applied)
	} else if code != 1 {
		t.Fatalf("the exchange plan exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the exchange plan", out, "Error: This plan may exchange the IDs of existing resources", a, b)
	collection := poolComputeCollection("instance-groups")
	requirePoolRequestCount(t, api, owner, http.MethodDelete, collection+"/"+a, 0)
	requirePoolRequestCount(t, api, owner, http.MethodDelete, collection+"/"+b, 0)
	if gotA, gotB := c.cliInstance(addrA), c.cliInstance(addrB); gotA.Attributes.UID != uidA || gotB.Attributes.UID != uidB || gotA.Status != "tainted" {
		t.Errorf("the exchange left %v and %v, want tainted %s and unchanged %s", gotA, gotB, uidA, uidB)
	}
	c.write(initial)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func TestAccInstanceGroup_ReplacementWithIgnoredPool(t *testing.T) {
	t.Parallel()
	for _, order := range []struct {
		name        string
		createFirst bool
	}{
		{name: "destroy-first"},
		{name: "create-first", createFirst: true},
	} {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			c, _, _, _ := newOwnFakeRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			const oldID, newID = "acc-group-ignore-pool", "acc-group-ignore-pool-new"
			c.write(poolBoundsConfig(instanceGroupType, oldID, clusterTypeRef, "control-plane = { size = 1 }"))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			oldUID := c.cliInstance(instanceGroupAddr).Attributes.UID
			c.write(fmt.Sprintf(`
resource %q "test" {
  id            = %q
  cluster_type  = %q
  allow_replace = true
  node_pool     = { gpu-workers = { size = 2 } }
  lifecycle {
    create_before_destroy = %t
    ignore_changes        = [node_pool["gpu-workers"]]
  }
}
`, instanceGroupType, newID, clusterTypeRef, order.createFirst))
			out := c.must("plan", "-out=replace.tfplan")
			mustSay(t, "replacement plan", out, "If the new group has no pool, apply stops and keeps the original.")
			flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
			if strings.Contains(flat, "Apply refuses that, sends nothing and keeps the row.") {
				t.Errorf("the replacement plan promises to keep the original group:\n%s", out)
			}
			collection := poolComputeCollection("instance-groups")
			writes := []string{"DELETE " + collection + "/" + oldID, "POST " + collection}
			if order.createFirst {
				writes[0], writes[1] = writes[1], writes[0]
			}
			sent := c.sendsOnly(writes, collection+"/"+oldID)
			c.must("apply", "replace.tfplan")
			sent("applying the replacement with an ignored pool")
			got := c.cliInstance(instanceGroupAddr).Attributes
			if got.ID != newID || got.UID == "" || got.UID == oldUID {
				t.Errorf("the replacement left ID %q and UID %q, want %q with a new UID", got.ID, got.UID, newID)
			}
			out = c.must("state", "show", instanceGroupAddr)
			mustSay(t, "the new group", out, `"gpu-workers" = { size = 2`)
			if strings.Contains(out, `"control-plane" = {`) {
				t.Errorf("the new group kept the old group's configured pool:\n%s", out)
			}
		})
	}
}
