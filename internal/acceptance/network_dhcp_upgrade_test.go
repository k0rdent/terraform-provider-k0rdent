package acceptance

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

// v0.1.0 plans false for omitted DHCP, but a refresh saved null when an API
// read omitted the field. Both forms must still describe the same network.
func TestAccNetwork_EVPNDHCPUpgradeFromV010(t *testing.T) {
	t.Parallel()
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, countsServed)
	rc, err := os.ReadFile(mirrorRelease(t, "0.1.0"))
	if err != nil {
		t.Fatal(err)
	}
	for _, saved := range []string{"false", "null"} {
		t.Run(saved, func(t *testing.T) {
			name := "acc-upgrade-dhcp-" + saved
			config := evpnConfig(name, "upgrade DHCP")
			c := newCLIRunWithConfig(t, func() string { return string(rc) })
			c.addEnv("TF_PLUGIN_CACHE_DIR", "")
			tr := newLifecycleTraceOf(t, name, c, endpoint)
			write := func(version, config string) {
				writeFile(t, filepath.Join(c.dir, "main.tf"), requirePrevious(version)+config)
			}
			write("0.1.0", config)
			c.must("init")
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			checkNetworkDHCPState(t, c, "false")

			tr.setEdit(func(resp *http.Response) error {
				return editClusterRead(resp, projectAPIPath("/networking/networks/"+name), func(row map[string]any) int {
					delete(row, "dhcpEnabled")
					return http.StatusOK
				})
			})
			if saved == "null" {
				c.must("apply", "-refresh-only", "-auto-approve")
				checkNetworkDHCPState(t, c, "null")
			}

			write(candidateVersion, config)
			c.must("init", "-upgrade")
			refreshed := checkNetworkDHCPPlan(t, c, []tfjson.Action{tfjson.ActionNoop})
			normalized := slices.ContainsFunc(refreshed.ResourceDrift, func(drift *tfjson.ResourceChange) bool {
				return drift.Address == networkAddr && networkDHCP(t, drift.Change.Before) == nil && networkDHCP(t, drift.Change.After) == false
			})
			if normalized != (saved == "null") {
				t.Errorf("saved DHCP %s: refresh reported a change from null to false = %t", saved, normalized)
			}
			withoutRefresh := []tfjson.Action{tfjson.ActionNoop}
			if saved == "null" {
				withoutRefresh = []tfjson.Action{tfjson.ActionUpdate}
			}
			checkNetworkDHCPPlan(t, c, withoutRefresh, "-refresh=false")

			// The API still omits the field. Persist the candidate's refresh,
			// then switch between omitted and explicit false in configuration.
			c.must("apply", "-refresh-only", "-auto-approve")
			checkNetworkDHCPState(t, c, "false")
			explicit := strings.Replace(config, "    mtu          = 9000", "    mtu          = 9000\n    dhcp_enabled = false", 1)
			write(candidateVersion, explicit)
			checkNetworkDHCPPlan(t, c, []tfjson.Action{tfjson.ActionNoop})
			write(candidateVersion, config)
			checkNetworkDHCPPlan(t, c, []tfjson.Action{tfjson.ActionNoop})
		})
	}
}

func checkNetworkDHCPState(t *testing.T, c *cliRun, want string) {
	t.Helper()
	var state tfjson.State
	if err := json.Unmarshal([]byte(c.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	if state.Values == nil || state.Values.RootModule == nil {
		t.Fatal("no root module in state")
	}
	for _, r := range state.Values.RootModule.Resources {
		if r.Address == networkAddr {
			got, err := json.Marshal(networkDHCP(t, r.AttributeValues))
			if err != nil || string(got) != want {
				t.Fatalf("DHCP in state = %s, want %s: %v", got, want, err)
			}
			return
		}
	}
	t.Fatal("no managed network in state")
}

func checkNetworkDHCPPlan(t *testing.T, c *cliRun, actions []tfjson.Action, args ...string) *tfjson.Plan {
	t.Helper()
	out, code := c.runCode(append([]string{"plan", "-out=dhcp.tfplan"}, args...)...)
	if code != 0 {
		t.Fatalf("plan %v exited %d:\n%s", args, code, out)
	}
	p := parsePlan(t, c.must("show", "-json", "dhcp.tfplan"))
	for _, r := range p.ResourceChanges {
		if r.Address == networkAddr {
			got := networkDHCP(t, r.Change.After)
			if !slices.Equal(r.Change.Actions, actions) || got != false {
				t.Fatalf("plan %v has actions %v and DHCP %v, want %v and false", args, r.Change.Actions, got, actions)
			}
			t.Logf("plan %v has actions %v and DHCP false", args, actions)
			return p
		}
	}
	t.Fatalf("no planned network in plan %v", args)
	return nil
}

func networkDHCP(t *testing.T, attributes any) any {
	t.Helper()
	values, ok := attributes.(map[string]any)
	if !ok {
		t.Fatal("expected network attributes")
	}
	evpn, ok := values["evpn"].(map[string]any)
	if !ok {
		t.Fatal("expected an EVPN network")
	}
	return evpn["dhcp_enabled"]
}
