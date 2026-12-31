package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestAccSubnetPool_CheckLeavesTheClustersSubnetAlone checks a cluster subnet
// whose pool the platform omits. State can omit the pool or retain its short
// name. The pool check must allow destroy and preserve the ownership error on
// forced replacement.
func TestAccSubnetPool_CheckLeavesTheClustersSubnetAlone(t *testing.T) {
	fakeOnly(t, "it imports a cluster's own subnet against the fake")
	t.Parallel()
	for _, recorded := range []bool{false, true} {
		for _, refresh := range []bool{true, false} {
			t.Run(fmt.Sprintf("recorded=%t/refresh=%t", recorded, refresh), func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				cluster := fmt.Sprintf("acc-pool-own-%t-%t", recorded, refresh)
				vpc, addr := "vpc-"+cluster+"-net", subnetType+".adopted"
				own := clusterConfig(cluster, 1)
				c.write(own)
				c.destroyOnCleanup()
				c.must("apply", "-auto-approve")
				c.write(own + fmt.Sprintf(`
resource %q "adopted" {
  id            = %q
  network       = %q
  display_name  = "cluster subnet"
  address_pool  = "pool-routable"
  prefix_length = 24
}
`, subnetType, vpc+"-sub", vpc))
				c.must("import", addr, accRegion+"/"+accProject+"/"+vpc+"/"+vpc+"-sub")
				if recorded {
					c.must("apply", "-auto-approve")
				}
				out, code := c.runCode("apply", "-auto-approve", "-replace="+addr)
				if code != 1 {
					t.Errorf("the forced replacement exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "the forced replacement", out, fmt.Sprintf("Error: The subnet %q is owned by the platform", vpc+"-sub"))
				mustNotSay(t, "the forced replacement", out, "Invalid address_pool URI")
				destroy := []string{"destroy", "-auto-approve"}
				if !refresh {
					destroy = append(destroy, "-refresh=false")
				}
				if out, code = c.runCode(destroy...); code != 0 {
					t.Errorf("the destroy exited %d, want 0:\n%s", code, out)
				}
				requireNoManagedState(t, c)
			})
		}
	}
}

// TestAccSubnetPool_CheckOnATenantsRow checks that a short pool name blocks
// forced replacement before the old subnet is deleted. An in-place edit can use
// the same pool's short name. A manually edited row with no pool still permits
// destroy.
func TestAccSubnetPool_CheckOnATenantsRow(t *testing.T) {
	fakeOnly(t, "it edits a subnet's state against the fake")
	t.Parallel()
	uri, short := fmt.Sprintf("%q", testSubnetPoolURI()), fmt.Sprintf("%q", accAddressPool)
	setUp := func(t *testing.T, id, row string) (*cliRun, string, func(string)) {
		t.Helper()
		c := newCLIRun(t)
		config := strings.Replace(subnetConfig(id+"-net", id), "  address_pool", "  allow_replace = true\n  address_pool", 1)
		c.write(config)
		c.destroyOnCleanup()
		c.must("apply", "-auto-approve")
		if row != uri {
			rewriteState(t, c, `"address_pool": `+uri, `"address_pool": `+row)
		}
		return c, config, subnetWrites(t, id)
	}
	for _, row := range []string{short, uri} {
		t.Run("replace-"+map[string]string{short: "short", uri: "uri"}[row], func(t *testing.T) {
			t.Parallel()
			id := "acc-pool-tenant-" + map[string]string{short: "short", uri: "uri"}[row]
			c, config, unchanged := setUp(t, id, row)
			c.write(strings.Replace(config, uri, short, 1))
			out, code := c.runCode("apply", "-auto-approve", "-replace="+subnetType+".test")
			if code != 1 {
				t.Errorf("the forced replacement exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the forced replacement", out, "Invalid address_pool URI")
			unchanged("the refused replacement")
			c.write(config)
		})
	}
	t.Run("same-pool", func(t *testing.T) {
		t.Parallel()
		c, config, unchanged := setUp(t, "acc-pool-same", uri)
		c.write(strings.Replace(config, uri, short, 1))
		if out := c.must("apply", "-auto-approve"); !strings.Contains(out, "0 added, 1 changed, 0 destroyed") {
			t.Errorf("naming the same pool another way isn't one change in place:\n%s", out)
		}
		unchanged("naming the same pool another way")
		requireNoChanges(t, c, "naming the same pool another way")
		c.must("destroy", "-auto-approve")
		requireNoManagedState(t, c)
	})
	t.Run("another-pool", func(t *testing.T) {
		t.Parallel()
		c, config, unchanged := setUp(t, "acc-pool-another", uri)
		c.write(strings.Replace(config, uri, `"cluster-local"`, 1))
		for _, args := range [][]string{{"plan"}, {"destroy", "-auto-approve"}} {
			out, code := c.runCode(args...)
			if code != 1 {
				t.Errorf("%s exited %d, want 1:\n%s", args[0], code, out)
			}
			mustSay(t, args[0], out, "Invalid address_pool URI", "self_link", "run `terraform destroy -refresh=false`")
		}
		unchanged("the refused plan and destroy")
		c.must("destroy", "-auto-approve", "-refresh=false")
		requireNoManagedState(t, c)
	})
	// Terraform plans a tainted row's create without the row, also for destroy.
	for _, pool := range []string{short, `"cluster-local"`} {
		t.Run("tainted/"+strings.Trim(pool, `"`), func(t *testing.T) {
			t.Parallel()
			c, config, unchanged := setUp(t, "acc-pool-tainted-"+map[bool]string{true: "same", false: "other"}[pool == short], uri)
			c.write(strings.Replace(config, uri, pool, 1))
			c.must("taint", subnetType+".test")
			mustSay(t, "the plan", c.must("plan", "-out=replace.tfplan"), "Warning: Invalid address_pool URI", "`terraform destroy` still works")
			out, code := c.runCode("apply", "replace.tfplan")
			if code != 1 {
				t.Errorf("the replacement of the tainted row exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the replacement of the tainted row", out, "Invalid address_pool URI", "self_link")
			unchanged("the refused replacement of the tainted row")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
	for _, refresh := range []bool{true, false} {
		t.Run(fmt.Sprintf("destroy-without-a-pool/refresh=%t", refresh), func(t *testing.T) {
			t.Parallel()
			c, _, _ := setUp(t, fmt.Sprintf("acc-pool-null-%t", refresh), "null")
			c.must("destroy", "-auto-approve", fmt.Sprintf("-refresh=%t", refresh))
			requireNoManagedState(t, c)
		})
	}
}

// subnetWrites counts the creates and deletes of one subnet.
func subnetWrites(t *testing.T, id string) func(string) {
	t.Helper()
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/networks/" + id + "-net/subnets"
	creates := &requestCounter{method: http.MethodPost, path: path}
	creates.start(t)()
	deletes := &requestCounter{method: http.MethodDelete, path: path + "/" + id}
	deletes.start(t)()
	return func(step string) {
		t.Helper()
		for _, sent := range []*requestCounter{creates, deletes} {
			if n, err := fakeServed(sent.method, sent.path); err != nil || n != sent.before {
				t.Errorf("%s sent %d %s %s: %v", step, n-sent.before, sent.method, sent.path, err)
			}
		}
	}
}
