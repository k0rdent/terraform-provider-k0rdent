package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func changeFailedCluster(row map[string]any, change string) {
	op, hasOperation := row["operation"].(map[string]any)
	switch change {
	case "active":
		row["state"] = "active"
		delete(row, "stateReason")
		delete(row, "stateMessage")
		if hasOperation {
			op["status"] = "succeeded"
		}
	case "cancelled":
		if hasOperation {
			op["status"] = "cancelled"
		}
	case "later-operation":
		if hasOperation {
			op["executionId"] = "later-operation"
		}
	case "later-completion":
		if hasOperation {
			op["completedAt"] = "2026-01-01T00:00:02Z"
		}
	case "different-uid":
		row["uid"] = "00000000-0000-4000-8000-000000000123"
	}
}

func failedRetryWorkspace(t *testing.T, name string, change func(map[string]any)) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			change(row)
			return http.StatusOK
		})
	})
	c.write(createOutcomeConfig(name, createFails, keepCreate+activeClusterPostcondition))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || !strings.Contains(out, "Error: Resource postcondition failed") {
		t.Fatalf("failed create fixture exited %d:\n%s", code, out)
	}
	assertCreateOutcome(t, c, name, "failed", false)
	return c
}

func TestAccCluster_FailedRetryRechecksSavedDelete(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, change := range []string{"active", "cancelled", "later-operation", "later-completion", "different-uid"} {
		t.Run(change, func(t *testing.T) {
			name := "acc-retry-changed-" + change
			path := clusterAPIPath(name)
			var changed atomic.Bool
			c := failedRetryWorkspace(t, name, func(row map[string]any) {
				if !changed.Load() {
					return
				}
				if change == "active" {
					row["state"] = "active"
					return
				}
				changeFailedCluster(row, change)
			})
			out, code := c.runCode("plan", "-out=retry.tfplan")
			if code != 0 || !strings.Contains(out, "1 to add, 0 to change, 1 to destroy") {
				t.Fatalf("retry plan exited %d:\n%s", code, out)
			}
			mustSay(t, "the failed-create replacement plan", out, "This plan can delete a cluster shared by two states")
			changed.Store(true)
			unchanged := clusterWrites(t, path)
			creates := countRequests(t, http.MethodPost, clusterCollection)
			out, code = c.runCode("apply", "retry.tfplan")
			if code != 1 {
				t.Errorf("stale replacement exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "stale retry", out, "changed since the plan", "Plan again")
			unchanged("stale retry")
			creates(0)
		})
	}
}

func TestAccCluster_FailedRetryDoesNotNeedAppliedRefresh(t *testing.T) {
	t.Parallel()
	const name = "acc-failed-after-recovery"
	var stage atomic.Int32
	c := failedRetryWorkspace(t, name, func(row map[string]any) {
		switch stage.Load() {
		case 1:
			changeFailedCluster(row, "active")
		case 2:
			changeFailedCluster(row, "later-completion")
		}
	})
	stage.Store(1)
	if out, code := c.runCode("plan", "-out=recovered.tfplan", "-detailed-exitcode"); code != 0 || !strings.Contains(out, "No changes.") {
		t.Fatalf("recovery plan exited %d:\n%s", code, out)
	}
	stage.Store(2)
	if out, code := c.runCode("plan", "-out=later.tfplan"); code != 0 || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
		t.Fatalf("later failed operation should plan an in-place wait, got %d:\n%s", code, out)
	}
}

func TestAccCluster_FailedCreateSavedExplicitDestroy(t *testing.T) {
	t.Parallel()
	for _, beforePlan := range []bool{true, false} {
		order := "recover-after-plan"
		if beforePlan {
			order = "recover-before-plan"
		}
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			name := "acc-explicit-" + order
			var recovered atomic.Bool
			c := failedRetryWorkspace(t, name, func(row map[string]any) {
				if recovered.Load() && row["state"] == "failed" {
					changeFailedCluster(row, "active")
				}
			})
			recovered.Store(beforePlan)
			out := c.must("plan", "-destroy", "-out=destroy.tfplan")
			mustSay(t, "explicit destroy plan", out, "0 to add, 0 to change, 1 to destroy")
			recovered.Store(true)
			c.must("apply", "destroy.tfplan")
			if err := checkGoneAt(clusterAPIPath(name))(nil); err != nil {
				t.Fatal(err)
			}
			requireNoManagedState(t, c)
		})
	}
}
