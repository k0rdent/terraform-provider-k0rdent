//go:build unix

package acceptance

import (
	"testing"
)

// shrinkRun has a configuration with one worker, and another run that shares
// its create token.
type shrinkRun struct {
	*cliRun
	other *cliRun
	name  string
	path  string
}

func newShrinkRun(t *testing.T, name, extra string) shrinkRun {
	t.Helper()
	fakeOnly(t, "it needs a second run between a plan and its apply")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	r := shrinkRun{cliRun: newCLIRun(t), other: newCLIRun(t), name: name, path: clusterAPIPath(name)}
	for _, c := range []*cliRun{r.cliRun, r.other} {
		c.addEnv("TF_VAR_create_token", name)
	}
	r.write(r.config(1, extra))
	return r
}

func (r shrinkRun) config(workers int, extra string) string {
	return claimTokenVariable + claimClusterConfig("test", r.name, "acceptance", workers, claimTokenInput+extra)
}

func (r shrinkRun) otherRunWants(workers int) {
	r.t.Helper()
	r.other.write(r.config(workers, ""))
	r.other.must("apply", "-auto-approve")
}

func (r shrinkRun) requireWorkers(want float64) {
	r.t.Helper()
	pools, isList := decodeFakeRow(r.t, r.path)["nodePools"].([]any)
	if !isList {
		r.t.Fatal("the cluster has no node pools")
	}
	for _, entry := range pools {
		if pool, ok := entry.(map[string]any); ok && pool["id"] == accWorkerPool {
			if pool["nodeCount"] != want {
				r.t.Errorf("the platform has %v workers, want %v", pool["nodeCount"], want)
			}
			return
		}
	}
	r.t.Errorf("no worker pool in %v", pools)
}

// TestAccCreateToken_SavedPlanNeverRemovesNodesItDidNotShow creates or resizes
// the cluster after planning. Applying the saved plan must send no writes
// because it didn't show the nodes to remove. The next plan shows the reduction
// so apply can proceed.
func TestAccCreateToken_SavedPlanNeverRemovesNodesItDidNotShow(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"came", "grew"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			r := newShrinkRun(t, "acc-shrink-"+change, "")
			if change == "grew" {
				r.otherRunWants(3)
			}
			out := r.must("plan", "-out=saved.tfplan", "-no-color")
			if change == "grew" {
				mustSay(t, "the plan", out, accWorkerPool+" from 3 to 1", "takeover_shrink")
			}
			r.otherRunWants(4)
			uid := fakeUID(t, r.path)
			unchanged := clusterWrites(t, r.path)
			out, code := r.runCode("apply", "-no-color", "saved.tfplan")
			if code != 1 {
				t.Fatalf("the saved plan exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the saved plan", out, "Provider produced inconsistent final plan", accWorkerPool+" from 4 to 1", "Plan again")
			unchanged("the saved plan")
			if rows := r.must("state", "list"); rows != "" {
				t.Errorf("the saved plan recorded %s", rows)
			}
			r.requireWorkers(4)

			mustSay(t, "the next plan", r.must("plan", "-out=again.tfplan", "-no-color"), accWorkerPool+" from 4 to 1", uid)
			r.must("apply", "again.tfplan")
			assertClusterInstance(t, r.cliRun, uid, "active", false)
			r.requireWorkers(1)
			r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
			r.must("destroy", "-auto-approve")
		})
	}
}

// TestAccCreateToken_ReplacementWithFewerNodes checks a replacement planned
// without the old row. The plan shows a takeover that reduces the node count.
// Deleting first creates a new cluster. With create_before_destroy, the
// provider adopts the existing cluster.
func TestAccCreateToken_ReplacementWithFewerNodes(t *testing.T) {
	t.Parallel()
	for order, extra := range map[string]string{
		"destroy-first": "", "create-first": "  lifecycle { create_before_destroy = true }\n",
	} {
		for _, mode := range []string{"saved", "direct"} {
			t.Run(order+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := newShrinkRun(t, "acc-shrink-"+order+"-"+mode, extra)
				r.write(r.config(4, extra))
				r.must("apply", "-auto-approve")
				uid := fakeUID(t, r.path)
				r.must("taint", clusterType+".test")
				r.write(r.config(1, extra))
				args := []string{"apply", "-auto-approve"}
				if mode == "saved" {
					r.must("plan", "-out=replace.tfplan")
					args = []string{"apply", "replace.tfplan"}
				}
				r.must(args...)
				now := fakeUID(t, r.path)
				if (now == uid) != (order == "create-first") {
					t.Errorf("the replacement went from UID %s to %s", uid, now)
				}
				assertClusterInstance(t, r.cliRun, now, "active", false)
				r.requireWorkers(1)
				r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
				r.must("destroy", "-auto-approve")
			})
		}
	}
}
