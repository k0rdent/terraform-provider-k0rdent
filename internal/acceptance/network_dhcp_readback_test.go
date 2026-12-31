package acceptance

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccNetwork_KeptEVPNCreateRequiresReplacementToDisableDHCP(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it omits DHCP while the network is creating")
	const name = "acc-kept-evpn-dhcp"
	object := projectAPIPath("/networking/networks/" + name)
	c := newCLIRun(t)
	var creating atomic.Bool
	creating.Store(true)
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, object, func(row map[string]any) int {
			if creating.Load() {
				row["state"] = "creating"
				delete(row, "dhcpEnabled")
			}
			return http.StatusOK
		})
	}, nil)

	const anchor = "    mtu          = 9000"
	enabled := strings.Replace(evpnConfig(name, "acceptance"), anchor, "    dhcp_enabled = true\n"+anchor, 1)
	kept := strings.Replace(enabled, "  evpn =", keepCreate+"  evpn =", 1)
	c.write(addLifecycleTimeout(kept, `"1s"`))
	t.Cleanup(func() {
		creating.Store(false)
		c.write(strings.Replace(enabled, "  evpn =", "  allow_replace = true\n  evpn =", 1))
		c.must("destroy", "-refresh=false", "-auto-approve")
	})
	mustSay(t, "kept create", c.must("apply", "-auto-approve"), "State records it untainted")
	uid := c.holds(networkAddr, object)
	checkNetworkDHCPState(t, c, "true")
	creating.Store(false)

	disabled := strings.Replace(kept, "dhcp_enabled = true", "dhcp_enabled = false", 1)
	c.write(disabled)
	if out, code := c.runCode("plan", "-refresh=false", "-out=without-permission.tfplan"); code != 1 {
		t.Errorf("changing DHCP without replacement permission exited %d:\n%s", code, out)
	} else {
		mustSay(t, "replacement guard", out, "would replace this network", "allow_replace")
	}

	c.write(strings.Replace(disabled, "  evpn =", "  allow_replace = true\n  evpn =", 1))
	c.must("plan", "-refresh=false", "-out=replace.tfplan")
	change := networkResumePlan(t, c, "replace.tfplan")[networkAddr]
	if !slices.Equal(change.Actions, []string{"delete", "create"}) {
		t.Errorf("changing DHCP planned %v, want replacement", change.Actions)
	}
	c.must("apply", "replace.tfplan")
	if got := c.holds(networkAddr, object); got == uid {
		t.Errorf("changing DHCP kept UID %s", uid)
	}
	checkNetworkDHCPState(t, c, "false")
	c.write(disabled)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func TestAccNetwork_ReportedEVPNDHCPKeepsDependents(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it sets DHCP in the fake's readback")
	for _, mode := range []string{"peer", "peer-allows-replacement", "replacement-trigger"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const anchor = "    mtu          = 9000"
			name := "acc-evpn-dhcp-" + mode
			object := projectAPIPath("/networking/networks/" + name)
			c := newCLIRun(t)
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, object, func(row map[string]any) int {
					row["dhcpEnabled"] = true
					return http.StatusOK
				})
			}, nil)

			first := evpnConfig(name, "acceptance")
			peer := strings.Replace(evpnConfig(name+"-peer", "acceptance"), `"test"`, `"peer"`, 1)
			peer = strings.Replace(peer, anchor, "    dhcp_enabled = "+networkAddr+".evpn.dhcp_enabled\n"+anchor, 1)
			address := networkType + ".peer"
			if mode == "peer-allows-replacement" {
				peer = strings.Replace(peer, "  evpn =", "  allow_replace = true\n  evpn =", 1)
			}
			if mode == "replacement-trigger" {
				address = "terraform_data.dependent"
				peer = `
resource "terraform_data" "dependent" {
  lifecycle {
    replace_triggered_by = [` + networkAddr + `.evpn.dhcp_enabled]
  }
}
`
			}
			c.write(first + peer)
			t.Cleanup(func() {
				c.write(first + peer)
				c.must("destroy", "-refresh=false", "-auto-approve")
			})
			c.must("apply", "-auto-approve")
			uid := c.holds(networkAddr, object)
			dep := c.must("state", "show", address)
			var peerUID string
			if mode != "replacement-trigger" {
				peerUID = c.holds(address, object+"-peer")
			}

			c.write(strings.Replace(first, anchor, "    dhcp_enabled = true\n"+anchor, 1) + peer)
			if mode == "peer" {
				c.must("plan", "-detailed-exitcode")
			} else {
				args := []string{"plan", "-out=dependent.tfplan"}
				if mode == "replacement-trigger" {
					args = append(args, "-refresh=false")
				}
				c.must(args...)
				if change := networkResumePlan(t, c, "dependent.tfplan")[address]; !slices.Equal(change.Actions, []string{"no-op"}) {
					t.Errorf("dependent planned %v, want no change", change.Actions)
				}
				c.must("apply", "dependent.tfplan")
			}
			if got := c.holds(networkAddr, object); got != uid {
				t.Errorf("setting reported DHCP changed network UID from %s to %s", uid, got)
			}
			if peerUID != "" {
				if got := c.holds(address, object+"-peer"); got != peerUID {
					t.Errorf("setting reported DHCP changed peer UID from %s to %s", peerUID, got)
				}
			} else if got := c.must("state", "show", address); got != dep {
				t.Errorf("setting reported DHCP changed the dependent state:\n%s\n%s", dep, got)
			}
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}
