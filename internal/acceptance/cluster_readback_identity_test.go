package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// Create taints a row it returns an error for, so with keep a readback that
// can't confirm the held UID must warn, and the next plans must keep the UID.
func TestAccKeptCreateReadbackIdentityStaysUntainted(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"other", "missing", "adopt"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			name := "acc-readback-identity-" + change
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var armed atomic.Bool
			var reads atomic.Int32
			proxyCluster(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, path, func(row map[string]any) int {
					if !armed.Load() {
						return http.StatusOK
					}
					// The wait, or the apply's plan check and adopt lookup, see the held UID first.
					if change == "adopt" && reads.Add(1) < 4 || change != "adopt" && (row["state"] != "active" || reads.Add(1) < 2) {
						return http.StatusOK
					}
					if change != "adopt" {
						row["state"], row["stateReason"], row["stateMessage"] = "failed", "RESERVATION_FAILED", "fixture failure"
					}
					if change == "other" {
						row["uid"] = "00000000-0000-4000-8000-000000000123"
					} else {
						delete(row, "uid")
					}
					return http.StatusOK
				})
			})
			config := createOutcomeConfig(name, name, keepCreate+activeClusterPostcondition)
			adopt := createOutcomeConfig(name, name, keepCreate+"  adopt_only = true\n")
			if change == "adopt" {
				if err := postFake(clusterCollection, fmt.Sprintf(
					`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"gpu-workers","nodeCount":2}],"tags":{%q:%q}}`,
					name, clusterTypeRef, name, createTokenKey, outcomeToken)); err != nil {
					t.Fatal(err)
				}
				awaitFakeState(t, path, "active")
				config = adopt
			}
			c.write(config)
			if out, ok := c.run("plan", "-out=create.tfplan"); !ok {
				t.Fatalf("create plan failed:\n%s", out)
			}
			armed.Store(true)
			out, code := c.runCode("apply", "create.tfplan")
			armed.Store(false)
			if want := map[bool]int{true: 0, false: 1}[change == "adopt"]; code != want || strings.Count(out, "Error:") > 1 {
				t.Fatalf("apply exited %d, want %d with at most the postcondition error:\n%s", code, want, out)
			}
			mustSay(t, "unconfirmed readback", out, "Warning: Could not confirm the cluster after create",
				"Could not confirm the cluster's identity", "State records the cluster UID untainted")
			written := "The create request was sent. Nothing more was written. Plan again"
			if change == "adopt" {
				written = "Nothing was written. Plan again"
			}
			mustSay(t, "unconfirmed readback", out, written)
			for _, unwanted := range []string{"The platform failed the cluster create", "Error: Could not confirm", "Error: The cluster did not become active"} {
				if strings.Contains(out, unwanted) {
					t.Errorf("unconfirmed readback says %q:\n%s", unwanted, out)
				}
			}
			uid := fakeUID(t, path)
			addr := clusterType + ".test"
			if got := c.cliInstance(addr); got.Status == "tainted" || got.Attributes.UID != uid || c.heldUID(addr) != uid || got.Attributes.State == "failed" {
				t.Fatalf("readback refusal state = %+v, want UID %s untainted and not failed", got, uid)
			}
			if _, marked := c.privateState(addr)["failed_create"]; marked {
				t.Fatal("an unconfirmed readback recorded a failed create")
			}
			unchanged := clusterWrites(t, path)
			if change != "adopt" {
				out, code = c.runCode("plan")
				if code != 0 || strings.Contains(out, "must be replaced") || !strings.Contains(out, "0 to destroy") && !strings.Contains(out, "No changes") {
					t.Fatalf("same-configuration plan after the refusal exited %d or replaced:\n%s", code, out)
				}
				c.write(adopt)
			}
			adoptPlan(t, c, uid)
			if out, ok := c.run("apply", "adopt.tfplan"); !ok {
				t.Fatalf("adopt apply failed:\n%s", out)
			}
			unchanged("plans and adopt after the readback refusal")
			if out, ok := c.run("destroy", "-auto-approve"); !ok {
				t.Fatalf("destroy after adopt failed:\n%s", out)
			}
		})
	}
}
