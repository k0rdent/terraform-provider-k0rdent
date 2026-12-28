package acceptance

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestAccReplacement_MissingParentKeepsTheObject(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/"
	remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
	for _, tc := range []struct {
		name, address, config, old, missing, path, warning string
	}{
		{
			"subnet", subnetAddr,
			subnetConfig("acc-move-net", "acc-move-subnet"),
			networkAddr + ".id", "acc-move-missing-net", scope + "networks/acc-move-net/subnets/acc-move-subnet",
			"Destination network not found",
		},
		{
			"peering", peeringAddr, peeringConfig("acc-move-owner", "acc-move-peer", remote),
			`"vpc-acc-move-owner"`, "vpc-acc-missing-owner", scope + "vpcs/vpc-acc-move-owner/peerings/acc-move-peer",
			"Destination VPC not found",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config := tc.config
			if tc.address == subnetAddr {
				config = inLast(config, "  allow_replace = true\n")
			}
			c := newCLIRun(t)
			c.write(config)
			c.destroyOnCleanup()
			t.Cleanup(func() { c.write(config) })
			c.must("apply", "-auto-approve")
			uid := c.heldUID(tc.address)
			if uid == "" {
				t.Fatal("the initial apply did not record a UID")
			}
			deletes := &requestCounter{method: http.MethodDelete, path: tc.path}
			deletes.start(t)()
			bad := strings.Replace(config, tc.old, strconv.Quote(tc.missing), 1)
			c.write(bad)
			plan, planCode := c.runCode("plan", "-detailed-exitcode")
			if planCode != 2 {
				t.Errorf("plan exited %d, want 2:\n%s", planCode, plan)
			}
			mustSay(t, "plan", plan, "Warning: "+tc.warning, tc.missing)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Errorf("apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "apply", out, "Error: "+tc.warning, tc.missing, "nothing was sent", "apply again")
			if n, err := fakeServed(deletes.method, deletes.path); err != nil || n != deletes.before {
				t.Errorf("apply sent %d DELETE requests for %s: %v", n-deletes.before, tc.path, err)
			}
			if got, _ := c.run("state", "list"); !strings.Contains(got, tc.address) {
				t.Errorf("state lost %s after apply:\n%s", tc.address, got)
			} else if gotUID := c.heldUID(tc.address); gotUID != uid {
				t.Errorf("state holds UID %q, want %q", gotUID, uid)
			}
			c.write(config)
			c.step("apply with the corrected parent", 0, "0 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
			c.write(bad)
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}

func TestAccReplacement_CreatesDestinationParent(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, tc := range []struct {
		name                                string
		serial, replaceNetwork, createFirst bool
	}{
		{name: "default"},
		{name: "serial", serial: true},
		{name: "replace-network", serial: true, replaceNetwork: true},
		{name: "create-first", createFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var parallelism []string
			if tc.serial {
				parallelism = []string{"-parallelism=1"}
			}
			t.Run("subnet", func(t *testing.T) {
				t.Parallel()
				prefix := "acc-subnet-parent-" + tc.name
				old, next, child := prefix+"-old", prefix+"-new", prefix+"-subnet"
				nextAddress := networkType + ".next"
				nextConfig := strings.Replace(evpnConfig(next, "acceptance"), `"test" {`, `"next" {`, 1)
				settings := "  allow_replace = true\n"
				if tc.createFirst {
					settings += "  lifecycle { create_before_destroy = true }\n"
				}
				initial := inLast(subnetConfig(old, child), settings)
				moved := strings.Replace(initial, networkAddr+".id", nextAddress+".id", 1) + nextConfig
				replace := ""
				if tc.replaceNetwork {
					initial += nextConfig
					replace = nextAddress
				}
				path := func(parent string) string {
					return projectAPIPath("/networking/networks/" + parent + "/subnets/" + child)
				}
				checkParentMove(t, initial, moved, subnetAddr, path(old), path(next), parallelism, replace, tc.createFirst)
			})
			if tc.replaceNetwork {
				return
			}
			t.Run("peering", func(t *testing.T) {
				t.Parallel()
				prefix := "acc-peer-parent-" + tc.name
				old, next, child := prefix+"-old", prefix+"-new", prefix+"-peer"
				remote := "/v1/regions/" + accRegion + "/projects/other/networking/vpcs/vpc-inference"
				initial := peeringConfig(old, child, remote)
				if tc.createFirst {
					initial = inLast(initial, "  lifecycle { create_before_destroy = true }\n")
				}
				nextConfig := strings.Replace(clusterConfig(next, 1), `"test" {`, `"next" {`, 1)
				moved := strings.Replace(initial, strconv.Quote("vpc-"+old), clusterType+".next.vpc", 1) + nextConfig
				path := func(owner string) string {
					return projectAPIPath("/networking/vpcs/vpc-" + owner + "/peerings/" + child)
				}
				checkParentMove(t, initial, moved, peeringAddr, path(old), path(next), parallelism, "", tc.createFirst)
			})
		})
	}
}

func checkParentMove(t *testing.T, initial, moved, addr, oldPath, nextPath string, parallelism []string, replace string, createFirst bool) {
	t.Helper()
	c := newCLIRun(t)
	c.write(initial)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(addr)
	c.write(moved)
	planArgs := append([]string{"plan", "-out=move.tfplan"}, parallelism...)
	if replace != "" {
		planArgs = append(planArgs, "-replace="+replace)
	}
	plan := c.must(planArgs...)
	mustSay(t, "move plan", plan, addr+" must be replaced")
	mustNotSay(t, "move plan", plan, "Destination network not found", "Destination VPC not found")
	out := c.must(append(append([]string{"apply"}, parallelism...), "move.tfplan")...)
	if createFirst {
		made := false
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, addr+": Creation complete") {
				made = true
			}
			if strings.HasPrefix(line, addr) && strings.Contains(line, ": Destroying...") && !made {
				t.Errorf("the replacement started deleting before creation finished:\n%s", out)
			}
		}
		if !made {
			t.Errorf("the replacement did not report creation complete:\n%s", out)
		}
	}
	if got := c.heldUID(addr); got == "" || got == uid || got != fakeUID(t, nextPath) {
		t.Errorf("the moved row has UID %q, want a new UID from %s", got, nextPath)
	}
	awaitFakeGone(t, oldPath)
}
