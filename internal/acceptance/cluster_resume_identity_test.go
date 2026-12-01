package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccKeptResumeRequiresHeldUID(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"poll", "readback"} {
		for _, change := range []string{"changed", "missing"} {
			t.Run(where+"-"+change, func(t *testing.T) {
				t.Parallel()
				name := "acc-resume-" + where + "-" + change
				c := newCLIRun(t)
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				var initialFault, resumed atomic.Bool
				var reads atomic.Int32
				t.Cleanup(func() { resumed.Store(false) })
				proxyCluster(t, c, func(resp *http.Response) error {
					return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
						if initialFault.CompareAndSwap(false, true) {
							return http.StatusForbidden
						}
						if resumed.Load() {
							// Read 1 is the update preflight, which must see the held
							// UID still creating for the resume to wait. The poll's
							// reads follow, then the readback. A poll that took
							// another UID's failure would blame the create.
							n := reads.Add(1)
							row["state"] = map[bool]string{true: "creating", false: "active"}[n == 1]
							if where == "poll" && n > 1 {
								row["state"], row["stateReason"] = "failed", "RESERVATION_FAILED"
							}
							if where == "poll" && n > 1 || n > 2 {
								if change == "changed" {
									row["uid"] = "00000000-0000-4000-8000-000000000123"
								} else {
									delete(row, "uid")
								}
							}
						}
						return http.StatusOK
					})
				})
				c.write(createOutcomeConfig(name, neverSettles, keepCreate+activeClusterPostcondition))
				out, code := c.runCode("apply", "-auto-approve")
				if code != 1 || !strings.Contains(out, "Warning: Could not confirm the cluster after create") {
					t.Fatalf("initial uncertain create exited %d:\n%s", code, out)
				}
				uid := assertCreateOutcome(t, c, name, "creating", false)
				out, code = c.runCode("plan", "-out=resume.tfplan")
				if code != 0 || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
					t.Fatalf("resume plan exited %d:\n%s", code, out)
				}
				resumed.Store(true)
				unchanged := clusterWrites(t, clusterAPIPath(name))
				out, code = c.runCode("apply", "resume.tfplan")
				if code != 1 {
					t.Fatalf("resume with %s UID exited %d, want 1:\n%s", change, code, out)
				}
				mustSay(t, "refused resume", out, "Could not confirm the cluster's identity", "Nothing was written. Plan again")
				for _, unwanted := range []string{"The cluster's create failed", "allow_replace", "-replace"} {
					if strings.Contains(out, unwanted) {
						t.Errorf("identity refusal advises %q:\n%s", unwanted, out)
					}
				}
				unchanged("resume with an unconfirmed UID")
				assertCreateOutcome(t, c, name, "creating", false)
				if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid {
					t.Fatalf("resume changed the recorded UID to %s, want %s", got.Attributes.UID, uid)
				}
				resumed.Store(false)
				if out, ok := c.run("destroy", "-auto-approve"); !ok {
					t.Fatalf("destroy after the refused resume failed:\n%s", out)
				}
			})
		}
	}
}

func TestAccKeptCreateWithoutLifecycleStateResumes(t *testing.T) {
	t.Parallel()
	const name = "acc-resume-no-lifecycle"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	var activeReads, hideState atomic.Int32
	var failed atomic.Bool
	t.Cleanup(func() { hideState.Store(0) })
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			if row["state"] == "active" && activeReads.Add(1) == 2 && failed.CompareAndSwap(false, true) {
				return http.StatusForbidden
			}
			if hideState.Load() > 0 {
				delete(row, "state")
			}
			return http.StatusOK
		})
	})
	c.write(createOutcomeConfig(name, "readback", keepCreate+activeClusterPostcondition))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || !failed.Load() {
		t.Fatalf("initial readback fault exited %d, injected %t:\n%s", code, failed.Load(), out)
	}
	uid := assertCreateOutcome(t, c, name, "", false)
	hideState.Store(1)
	out, code = c.runCode("plan", "-out=resume.tfplan")
	if code != 0 || !strings.Contains(out, "+ state") || !strings.Contains(out, "(known after apply)") || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
		t.Fatalf("a kept row without lifecycle state didn't plan a resume:\n%s", out)
	}
	unchanged := clusterWrites(t, clusterAPIPath(name))
	out, code = c.runCode("apply", "resume.tfplan")
	if code != 1 {
		t.Fatalf("resume without lifecycle state exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "unconfirmed readiness", out, "Could not confirm the resumed cluster is ready", "Nothing was written", "Plan again")
	unchanged("resume without lifecycle state")
	assertCreateOutcome(t, c, name, "", false)

	hideState.Store(0)
	if out, ok := c.run("plan", "-out=ready.tfplan"); !ok {
		t.Fatalf("readiness recovery plan failed:\n%s", out)
	}
	if out, ok := c.run("apply", "ready.tfplan"); !ok {
		t.Fatalf("resume after lifecycle state returned failed:\n%s", out)
	}
	assertCreateOutcome(t, c, name, "active", false)
	if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid {
		t.Fatalf("recovery changed UID to %s, want %s", got.Attributes.UID, uid)
	}
}
