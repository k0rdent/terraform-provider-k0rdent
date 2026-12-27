package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const activeClusterPostcondition = `
  lifecycle {
    postcondition {
      condition     = self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
`

func TestAccCluster_FailedCreateReplacesTheRecordedUID(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, tc := range []struct {
		name, settings string
		keep           bool
	}{
		{"default", "", false},
		{"token", `  create_token = "failed-create-token"` + "\n", false},
		{"keep", keepCreate, true},
		{"keep-and-token", keepCreate + `  create_token = "failed-create-token"` + "\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-failed-create-" + tc.name
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			settings := tc.settings
			if tc.keep {
				settings += activeClusterPostcondition
			}
			c.write(importedFailed(name, createFails, settings))
			creates := countRequests(t, http.MethodPost, clusterCollection)
			deletes := countRequests(t, http.MethodDelete, path)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || strings.Count(out, "Error:") != 1 {
				t.Fatalf("failed create exited %d, want 1 with one error:\n%s", code, out)
			}
			mustSay(t, "failed create", out, "RESERVATION_FAILED", "no hosts could be reserved")
			if tc.keep {
				mustSay(t, "kept create", out, "Warning: The platform failed the cluster create", "Error: Resource postcondition failed")
			} else {
				mustSay(t, "tainted create", out, "Error: The cluster did not become active", "The next apply plans to replace it")
			}
			uid := assertCreateOutcome(t, c, name, "failed", !tc.keep)
			c.write(importedFailed(name, name, settings))
			out = c.must("plan", "-out=retry.tfplan")
			mustSay(t, "retry plan", out, "1 to add, 0 to change, 1 to destroy", uid)
			if tc.keep {
				mustSay(t, "retry plan", out, "after its create failed", "deletes UID "+uid, "RESERVATION_FAILED")
			}
			c.must("apply", "retry.tfplan")
			creates(2)
			deletes(1)
			if got := assertCreateOutcome(t, c, name, "active", false); got == uid {
				t.Fatalf("replacement still holds failed UID %s", uid)
			}
		})
	}
}

func TestAccCluster_KeptCreateReadbackFailureDoesNotReplace(t *testing.T) {
	t.Parallel()
	const name = "acc-create-failed-at-readback"
	c := newCLIRun(t)
	path := clusterAPIPath(name)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	var active atomic.Int32
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, path, func(row map[string]any) int {
			if row["state"] == "active" && active.Add(1) >= 2 {
				row["state"], row["stateReason"] = "failed", "INSUFFICIENT_CAPACITY"
				row["stateMessage"] = "failed between wait and readback"
			}
			return http.StatusOK
		})
	})
	c.write(createOutcomeConfig(name, name, keepCreate+activeClusterPostcondition))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("create failed at readback exited %d:\n%s", code, out)
	}
	mustSay(t, "failed readback", out, "Warning: The platform failed the cluster create", "Error: Resource postcondition failed", "INSUFFICIENT_CAPACITY")
	assertCreateOutcome(t, c, name, "failed", false)
	mustNotSay(t, "plan after failed readback", c.must("plan"), "1 to destroy", "must be replaced")
}

func TestAccCluster_KeptFailedCreateCanStayOrRecover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ marker, settings string }{
		{createFails, "  on_failed = \"keep\"\n"},
		{watchdogFails, ""},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			name := "acc-kept-" + tc.marker
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "500ms")
			c.write(importedFailed(name, tc.marker, keepCreate+tc.settings))
			mustSay(t, "kept create", c.must("apply", "-auto-approve"), "Warning: The platform failed the cluster create")
			if tc.marker == watchdogFails {
				awaitFakeState(t, clusterAPIPath(name), "active")
			}
			c.must("plan", "-detailed-exitcode")
		})
	}
}
