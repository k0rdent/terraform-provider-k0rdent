package acceptance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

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
