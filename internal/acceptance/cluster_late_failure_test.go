package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// A kept create that the platform fails after the apply stopped watching it:
// the first re-plan waits in place, its apply records the failure, and the
// plan after it replaces the cluster. A plan that also renames the cluster
// still ends with a result that matches it, and one that stops naming a pool
// waits out the failure window once.
func TestAccCluster_KeptCreateLaterFailedConverges(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"same", "renamed", "narrowed"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			name := "acc-late-failure-" + change
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var hidden atomic.Bool
			proxyCluster(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, path, func(map[string]any) int {
					if hidden.CompareAndSwap(false, true) {
						return http.StatusForbidden
					}
					return http.StatusOK
				})
			})
			c.write(createOutcomeConfig(name, createFails, keepCreate+activeClusterPostcondition))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || !strings.Contains(out, "Warning: Could not confirm the cluster after create") {
				t.Fatalf("unconfirmed create exited %d:\n%s", code, out)
			}
			awaitFakeState(t, path, "failed")
			uid := fakeUID(t, path)
			display := createFails
			if change == "renamed" {
				display += "-renamed"
			}
			config := createOutcomeConfig(name, display, keepCreate+activeClusterPostcondition)
			if change == "narrowed" {
				config = strings.Replace(config, "    \"control-plane\" = { node_count = 1 }\n", "", 1)
				config = strings.Replace(config, `"`+accWorkerPool+`"   =`, `"`+accWorkerPool+`" =`, 1)
			}
			c.write(config)
			out, code = c.runCode("plan", "-out=wait.tfplan")
			if code != 0 || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
				t.Fatalf("first plan after the failure exited %d:\n%s", code, out)
			}
			mustSay(t, "first plan", out, "If it stays `failed` that long, apply records the failure without deleting the cluster.", "The next normal plan can replace it if the failure policy allows replacement.", "The original non-cancelled execution, UID, completion time and failed state must still match.")
			flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
			for _, unwanted := range []string{"-replace", "allow_replace", "the apply fails and nothing is deleted"} {
				if strings.Contains(flat, unwanted) {
					t.Errorf("first plan after the failure says %q:\n%s", unwanted, out)
				}
			}
			out, code = c.runCode("apply", "wait.tfplan")
			if code != 1 || strings.Count(out, "Error:") != 1 {
				t.Fatalf("wait apply exited %d, want 1 with only the postcondition error:\n%s", code, out)
			}
			mustSay(t, "wait apply", out, "Warning: The platform failed the cluster create", "Error: Resource postcondition failed")
			if n := strings.Count(out, "Warning: The platform failed the cluster create"); n != 1 {
				t.Errorf("wait apply reported the failure %d times, want once", n)
			}
			if strings.Contains(out, "inconsistent result") {
				t.Fatalf("wait apply returned a result that doesn't match its plan:\n%s", out)
			}
			assertCreateOutcome(t, c, name, "failed", false)
			if got := c.cliInstance(clusterType + ".test"); got.Attributes.DisplayName != display {
				t.Errorf("display_name = %q, want %q", got.Attributes.DisplayName, display)
			}
			out, code = c.runCode("plan", "-out=replace.tfplan")
			if code != 0 || !strings.Contains(out, "1 to add, 0 to change, 1 to destroy") || !strings.Contains(out, uid) {
				t.Fatalf("plan after the recorded failure didn't replace %s:\n%s", uid, out)
			}
		})
	}
}
