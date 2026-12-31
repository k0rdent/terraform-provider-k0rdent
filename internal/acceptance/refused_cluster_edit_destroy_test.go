package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// The value can resolve during the apply, after the plan had nothing to check.
func TestAccCluster_CountKnownAtApplyIsRefusedBeforeAnythingIsSent(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const name = "acc-refused-late-count"
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	ref := boundsVersion("gpu-poolgrow", "eeeeeeee", 1)
	c.write(editedObject(clusterType, name, ref, "workers = { node_count = 2 }", ""))
	c.must("apply", "-auto-approve")
	late := editedObject(clusterType, name, ref, "workers = { node_count = tonumber(terraform_data.count.output) }", `display_name = "renamed"`) + `
resource "terraform_data" "count" { input = 20 }
`
	c.write(late)
	sentNothing := c.sendsNothingTo(clusterAPIPath(name))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Errorf("the apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply", out, "Error: "+poolBoundsSummary)
	sentNothing("the refused count")
	c.must("destroy", "-auto-approve")
}

func TestAccCluster_FailedCreateResumeWarnsOfRefusedEdit(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const name = "acc-refused-resume-edit"
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	ref := boundsVersion("gpu-poolgrow", "eeeeeeee", 1)
	object := clusterAPIPath(name)
	config := func(display string) string {
		return editedObject(clusterType, name, ref, "workers = { node_count = 2 }", fmt.Sprintf(
			"display_name = %q\n  create_token = %q\n  on_create_timeout = \"keep\"", display, name))
	}
	c.write(config(createFails))
	out, _ := c.runCode("apply", "-auto-approve")
	mustSay(t, "failed create", out, "The platform failed the cluster create")
	if rows := c.rowsAt(clusterType + ".test"); len(rows) != 1 || rows[0].tainted {
		t.Fatalf("the failed create left %v, want an untainted row:\n%s", rows, out)
	}
	proxyClusterRequestsTo(t, c, c.endpoint(), func(resp *http.Response) error {
		if resp.Request.URL.Path == ref {
			return editClusterRead(resp, ref, func(row map[string]any) int {
				pools, ok := row["nodePools"].([]any)
				if !ok {
					t.Error("the ClusterType response has no node pools")
					return http.StatusBadGateway
				}
				for _, value := range pools {
					pool := asObject(value)
					if pool["id"] == "workers" {
						pool["nodeCountMin"] = 3
						return http.StatusOK
					}
				}
				t.Error("the ClusterType response has no workers pool")
				return http.StatusBadGateway
			})
		}
		return editClusterRead(resp, object, func(row map[string]any) int {
			// The latest operation no longer proves the recorded create failed.
			if operation := asObject(row["operation"]); operation != nil {
				operation["executionId"] = "later-operation"
			}
			return http.StatusOK
		})
	}, nil)
	t.Cleanup(func() {
		c.must("destroy", "-auto-approve")
		requireNoManagedState(t, c)
	})
	c.write(config("renamed"))
	out, code := c.runCode("plan", "-refresh=false", "-detailed-exitcode", "-out=edit.tfplan")
	if code != 2 {
		t.Fatalf("the resume plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "resume plan", out, "will be updated in-place", "Warning: "+poolBoundsSummary)
	sentNothing := c.sendsNothingTo(object)
	out, code = c.runCode("apply", "edit.tfplan")
	if code != 1 {
		t.Errorf("the resume apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "resume apply", out, "Error: "+poolBoundsSummary, "This apply sent nothing that changes the cluster.")
	sentNothing("the refused resume edit")
}

// A cluster whose create failed, and a tainted one, are replaced by the next
// apply. If the new create can't work, that apply must delete nothing, leave
// the row as it was and not depose it, and `terraform destroy` must still plan.
func TestAccCluster_RefusedReplacementLeavesDestroyWorking(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for state, display := range map[string]string{"failed": createFails, "tainted": "acceptance"} {
		for edit, tc := range map[string]struct{ pools, summary string }{
			"count": {"workers = { node_count = 20 }", poolBoundsSummary},
			"pool":  {"workers = { node_count = 2 }, gpu2 = { node_count = 1 }", "Node pool is absent from the ClusterType"},
			"label": {`workers = { node_count = 2, labels = { "kubernetes.io/role" = "x" } }`, "Invalid node label key"},
		} {
			for _, first := range []bool{false, true} {
				name := fmt.Sprintf("acc-%s-%s", state, edit)
				more := fmt.Sprintf("display_name = %q\n  create_token = %q\n  on_create_timeout = \"keep\"", display, name)
				if first {
					name += "-cbd"
					more += "\n  lifecycle { create_before_destroy = true }"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					refusedReplacement(t, name, state, more, tc.pools, tc.summary)
				})
			}
		}
	}
}

func refusedReplacement(t *testing.T, name, state, more, pools, summary string) {
	t.Helper()
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	config := func(pools string) string {
		return editedObject(clusterType, name, boundsVersion("gpu-poolgrow", "eeeeeeee", 1), pools, more)
	}
	c.write(config("workers = { node_count = 2 }"))
	out, code := c.runCode("apply", "-auto-approve")
	if failed := state == "failed"; failed != (code == 1 || strings.Contains(out, "failed the cluster create")) {
		t.Fatalf("the create exited %d:\n%s", code, out)
	}
	if state == "tainted" {
		c.must("taint", clusterType+".test")
	}
	before := c.rowsAt(clusterType + ".test")
	destroyed := false
	t.Cleanup(func() {
		if !destroyed {
			c.write(config("workers = { node_count = 2 }"))
			c.must("destroy", "-auto-approve")
		}
	})

	c.write(config(pools))
	out, code = c.runCode("plan", "-detailed-exitcode", "-out=edit.tfplan")
	if code != 2 {
		t.Fatalf("the plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "plan", out, "Warning: "+summary)
	sentNothing := c.sendsNothingTo(clusterAPIPath(name))
	for _, args := range [][]string{{"apply", "edit.tfplan"}, {"apply", "-auto-approve"}} {
		if out, code = c.runCode(args...); code != 1 {
			t.Errorf("%v exited %d, want 1:\n%s", args, code, out)
		}
		rows := c.rowsAt(clusterType + ".test")
		if len(before) != 1 || len(rows) != 1 || rows[0].uid != before[0].uid || rows[0].tainted != before[0].tainted || rows[0].deposed {
			t.Errorf("%v left the rows %v, want the one it found, %v:\n%s", args, rows, before, out)
		}
	}
	mustSay(t, "apply", out, "Error: "+summary)
	sentNothing("the refused replacement")
	requirePoolPlanExit(t, c, 2, "-destroy")
	c.must("destroy", "-auto-approve")
	destroyed = true
	requireNoManagedState(t, c)
}

// An upgrade needs the ClusterType's versions. A plan that can't read them
// warns, so `terraform destroy` still works, and the apply sends nothing.
func TestAccCluster_UnreadVersionsLeaveDestroyWorking(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	list := poolBoundsCatalog + "gpu-poolgrow/versions"
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"list-403", list, http.StatusForbidden},
		{"list-503", list, http.StatusServiceUnavailable},
		{"version-403", boundsVersion("gpu-poolgrow", "eeeeeeee", 2), http.StatusForbidden},
		{"version-503", boundsVersion("gpu-poolgrow", "eeeeeeee", 2), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-unread-" + tc.name
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			config := func(version int) string {
				return editedObject(clusterType, name, boundsVersion("gpu-poolgrow", "eeeeeeee", version), "workers = { node_count = 2 }", "timeouts { update = \"5s\" }")
			}
			c.write(config(1))
			c.must("apply", "-auto-approve")
			var writes atomic.Int32
			proxyClusterRequestsTo(t, c, c.endpoint(), nil, func(w http.ResponseWriter, req *http.Request) bool {
				if writesTo(req.Method, req.URL.Path, clusterAPIPath(name)) && req.Method != http.MethodDelete {
					writes.Add(1)
				}
				if req.Method != http.MethodGet || req.URL.Path != tc.path {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "600") // Longer than the provider's retries last, so it gives up at once.
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"no"}}`, tc.status)
				return true
			})
			c.write(config(2))
			out, code := c.runCode("plan", "-detailed-exitcode")
			if code != 2 {
				t.Errorf("the plan exited %d, want 2:\n%s", code, out)
			}
			if out, code = c.runCode("apply", "-auto-approve"); code != 1 || writes.Load() != 0 {
				t.Errorf("the apply exited %d and sent %d writes, want 1 and none:\n%s", code, writes.Load(), out)
			}
			mustSay(t, "apply", out, "Error: Could not")
			requirePoolPlanExit(t, c, 2, "-destroy")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}
