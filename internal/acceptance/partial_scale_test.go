package acceptance

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAccCluster_PartialScale(t *testing.T) {
	fakeOnly(t, "it drives the fake's partial scale outcomes")
	t.Parallel()
	for _, tc := range []struct{ outcome, summary, reason string }{
		{"timeout", "The scale timed out", "TIMEOUT"},
		{"cancel", "The scale was cancelled", "CANCELLED"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			name, marker := "acc-partial-"+tc.outcome, "fake-scale-partial-"+tc.outcome
			c := newCLIRun(t)
			c.write(markedClusterConfig(name, marker, 1))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()

			c.write(markedClusterConfig(name, marker, 3))
			checkPartialScale(t, c, clusterAddr, "node_count", tc.summary, tc.reason,
				"2 of 3 requested worker nodes joined.", "2 node(s) in `gpu-workers` (requested 3)")
			checkFakeStateNow(t, name, "active")
			mustSay(t, "next plan", c.must("plan"), "node_count = 2 -> 3")
			c.must("apply", "-auto-approve")
			c.must("plan", "-detailed-exitcode")
		})
	}
}

func checkPartialScale(t *testing.T, c *cliRun, addr, count string, wants ...string) {
	t.Helper()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || strings.Contains(out, "inconsistent result") {
		t.Fatalf("partial scale exited %d, want a provider error:\n%s", code, out)
	}
	mustSay(t, "partial scale", out, wants...)
	// A normal plan refreshes first and would hide a stale count from Update.
	var state struct {
		Resources []struct {
			Instances []struct {
				Attributes struct {
					Pools map[string]map[string]json.RawMessage `json:"node_pool"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(c.must("state", "pull")), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Resources) != 1 || len(state.Resources[0].Instances) != 1 {
		t.Fatalf("expected one instance of %s in state", addr)
	}
	got := state.Resources[0].Instances[0].Attributes.Pools[accWorkerPool][count]
	if string(got) != "2" {
		t.Errorf("%s %s before refresh = %s, want 2", addr, count, got)
	}
	mustSay(t, "plan without refresh", c.must("plan", "-refresh=false"),
		count+" = 2 -> 3", "0 to add, 1 to change, 0 to destroy")
}
