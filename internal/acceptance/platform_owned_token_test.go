package acceptance

import (
	"fmt"
	"testing"
)

// The configuration of an imported platform-owned network has a `create_token`
// and no `id`. A forced replacement would give a new network the ID that comes
// from the token, and forget the platform's. It's refused, a plain apply works
// as the error says, and destroy only drops the row.
func TestAccPlatformOwned_ReplacementNamedByTokenIsRefused(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, token := range []string{"known", "late"} {
		t.Run(token, func(t *testing.T) {
			t.Parallel()
			cluster := "acc-owned-tok-" + token
			id := "vpc-" + cluster + "-net"
			c := newCLIRun(t)
			t.Cleanup(func() { c.run("destroy", "-auto-approve", "-refresh=false") })
			c.write(clusterConfig(cluster, 1))
			c.must("apply", "-auto-approve")
			value, late := `"acc-owned-tok"`, ""
			config := func() string {
				return clusterConfig(cluster, 1) + late + fmt.Sprintf("resource %q \"adopted\" {\n  allow_replace = true\n  create_token = %s\n"+
					"  display_name = \"cluster network\"\n  evpn = { service_type = \"l2vpn\", vlan_id = \"4002\" }\n}\n", networkType, value)
			}
			c.write(config())
			c.must("import", networkType+".adopted", accRegion+"/"+accProject+"/"+id)
			path := generatedProjectPath + accProject + "/networking/networks"
			uid := fakeUID(t, path+"/"+id)
			creates := countCreates(t, c, path)
			if token == "late" {
				value, late = "terraform_data.token.output", "resource \"terraform_data\" \"token\" {\n  input = \"acc-owned-tok\"\n}\n"
				c.write(config())
			}
			out, code := c.runCode("apply", "-auto-approve", "-replace="+networkType+".adopted")
			if code != 1 {
				t.Fatalf("the replacement exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the replacement", out, fmt.Sprintf("Error: The network %q is owned by the platform", id), "apply without `-replace`")
			c.requireRow(networkType+".adopted", uid, "after the refusal")
			c.must("apply", "-auto-approve")
			c.requireRow(networkType+".adopted", uid, "after a plain apply")
			c.must("plan", "-detailed-exitcode")
			creates(0)
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}
