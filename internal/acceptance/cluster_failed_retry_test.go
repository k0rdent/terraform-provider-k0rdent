package acceptance

import (
	"encoding/json"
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
	case "no-execution":
		delete(op, "executionId")
	}
}

func failedRetryWorkspace(t *testing.T, name string, change func(map[string]any)) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			if op, ok := row["operation"].(map[string]any); ok && op["status"] == "failed" {
				if _, present := op["completedAt"]; !present {
					op["completedAt"] = "2026-01-01T00:00:01Z"
				}
			}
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

func TestAccFailedRetryRechecksSavedDelete(t *testing.T) { //nolint:paralleltest // Counts every cluster create the fake serves.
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
			changed.Store(true)
			unchanged := clusterWrites(t, path)
			creates := &requestCounter{method: http.MethodPost, path: clusterCollection}
			creates.start(t)()
			out, code = c.runCode("apply", "retry.tfplan")
			if code != 1 {
				t.Errorf("stale replacement exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "stale retry", out, "changed since the plan", "Plan again")
			unchanged("stale retry")
			requireCreateCount(t, creates, 0)
		})
	}
}

func TestAccFailedRetryDoesNotNeedAppliedRefresh(t *testing.T) {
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

func TestAccFailedRetryNeedsACreateExecution(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"executionId", "completedAt"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			name := "acc-failed-without-" + strings.ToLower(missing)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			proxyCluster(t, c, func(resp *http.Response) error {
				edit := func(row map[string]any) {
					if op, ok := row["operation"].(map[string]any); ok {
						delete(op, missing)
					}
				}
				if resp.StatusCode == http.StatusCreated && resp.Request.URL.Path == clusterCollection && resp.Request.Method == http.MethodPost {
					original := resp.Body
					defer original.Close()
					var row map[string]any
					if err := json.NewDecoder(original).Decode(&row); err != nil {
						return err
					}
					edit(row)
					return rewriteResponse(resp, http.StatusCreated, row)
				}
				return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
					edit(row)
					return http.StatusOK
				})
			})
			c.write(createOutcomeConfig(name, createFails, keepCreate))
			if out, ok := c.run("apply", "-auto-approve"); !ok {
				t.Fatalf("fixture failed:\n%s", out)
			}
			assertCreateOutcome(t, c, name, "failed", false)
			if _, marked := c.privateState(clusterType + ".test")["failed_create"]; marked {
				t.Fatalf("a create without %s set a failure mark", missing)
			}
			if out, code := c.runCode("plan"); code != 0 || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
				t.Fatalf("unproven failure should plan an in-place wait, got %d:\n%s", code, out)
			}
		})
	}
}

func TestAccFailedCreateSavedExplicitDestroy(t *testing.T) {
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
			if out, ok := c.run("plan", "-destroy", "-out=destroy.tfplan"); !ok || !strings.Contains(out, "0 to add, 0 to change, 1 to destroy") {
				t.Fatalf("explicit destroy plan failed:\n%s", out)
			}
			recovered.Store(true)
			if out, ok := c.run("apply", "destroy.tfplan"); !ok {
				t.Fatalf("explicit saved destroy failed:\n%s", out)
			}
			if err := checkGoneAt(clusterAPIPath(name))(nil); err != nil {
				t.Fatal(err)
			}
			requireNoManagedState(t, c)
		})
	}
}
