//go:build unix

package acceptance

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
)

func TestAccCluster_KeepsTheAdoptedObjectAcrossApplies(t *testing.T) {
	fakeOnly(t, "it checks that deposed cleanup leaves an adopted cluster")
	t.Parallel()
	for _, mode := range []string{"apply", "saved-plan"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			id := "acc-cluster-ownership-receipt-" + mode
			checkSplitDeposed(t, adoptedClusterCase(id), mode, id)
		})
	}
}

func TestAccCluster_KeepsTheAdoptedObjectInOneApply(t *testing.T) {
	fakeOnly(t, "it checks that the second half of a replacement leaves an adopted cluster")
	t.Parallel()
	for _, mode := range []string{"apply", "saved-plan"} {
		for _, refresh := range []string{"true", "false"} {
			t.Run(mode+"/refresh="+refresh, func(t *testing.T) {
				t.Parallel()
				id := "acc-cluster-one-apply-" + mode + "-" + refresh
				checkTaintedReplacement(t, adoptedClusterCase(id), mode, "-refresh="+refresh, id)
			})
		}
	}
}

func adoptedClusterCase(id string) generatedCreateCase {
	return generatedCreateCase{
		name: "cluster", resource: clusterType, collection: generatedProjectPath + accProject + "/compute/clusters",
		fields: fmt.Sprintf(`  id = %q
  cluster_type = %q
  allow_replace = true
  node_pool = {
    %q = { node_count = 1 }
    %q = { node_count = 1 }
  }
`, id, clusterTypeRef, accControlPlanePool, accWorkerPool),
	}
}

func TestAccCluster_DeletesAnAdoptionThatStoppedWaiting(t *testing.T) {
	fakeOnly(t, "it keeps the adopted cluster creating until destroy")
	t.Parallel()
	checkKeptClusterAdoption(t, "acc-adopted-cluster-timeout", neverSettles, "1s", false)
}

func TestAccCluster_DeletesAFailedCreateItTookOver(t *testing.T) {
	fakeOnly(t, "it loses the state of a cluster whose create failed")
	t.Parallel()
	checkKeptClusterAdoption(t, "acc-adopted-cluster-failed", createFails, "10s", true)
}

func TestAccCluster_RecoversFailedCreateAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the first create needs to stay in flight until the retry can watch it fail")
	p := newPipelineRun(t, "lost-failed")
	defer p.verifyBackend()
	config, vars := p.failedInputs()
	p.recorder.failFirstCreateWithName(p.name, createFails+" "+createsSlowly)
	var initial pipelineInitialFailure
	p.recorder.setResponseEdit(func(resp *http.Response) error { return initial.edit(p.path, resp) })
	p.plan("killed", 0)
	p.applyKilled("killed", http.MethodPost, clusterCollection)
	p.recorder.setResponseEdit(nil)
	readOriginal := func(row map[string]any) {
		if row["uid"] == initial.uid {
			// Serve the submitted name so the marker only affects the fake.
			row["displayName"] = vars["TF_VAR_display_name"]
		}
	}
	p.editReads(func(row map[string]any) int {
		readOriginal(row)
		return http.StatusOK
	})
	p.requireNoManagedState()
	p.reclaimBackendLock()
	original := p.observe()
	if original.Tags[createTokenKey] != p.token {
		t.Fatal("the accepted create did not leave its token on the cluster")
	}

	recovery := p.freshWorkingDirectory()
	recovery.requireFailedInputs(config, vars)
	start := p.recorder.mark()
	_, plan := recovery.plan("recover", 0)
	recovery.requireActions("empty-state recovery", plan, "create")
	recovery.onlyChange(plan)
	sawOriginalRunning := false
	recovery.editReads(func(row map[string]any) int {
		readOriginal(row)
		op := pipelineOperation(row)
		sawOriginalRunning = sawOriginalRunning || (row["uid"] == initial.uid && row["state"] == "creating" &&
			op["executionId"] == initial.execution && op["status"] == "running")
		return http.StatusOK
	})
	out := recovery.applyExpect("recover", 1)
	recovery.editReads(func(row map[string]any) int {
		readOriginal(row)
		return http.StatusOK
	})
	if !sawOriginalRunning {
		t.Fatal("the retry did not see the original create execution still running")
	}
	want := []string{"Error: The cluster's create failed", "Error: Resource postcondition failed"}
	if got := pipelineErrors.FindAllString(out, -1); !slices.Equal(got, want) {
		t.Fatalf("recovery failed with %q, want %q:\n%s", got, want, out)
	}
	mustSay(t, "recovery", out, "its create token matches", "the next plan replaces it")
	failed := recovery.originalTimedFailure(&initial)
	rows := recovery.state()
	if len(rows) != 1 || rows[0].status != "tainted" || rows[0].attributes.UID != failed.UID || rows[0].attributes.State != "failed" {
		t.Fatalf("recovery recorded %+v, want one tainted row over the failed cluster %s", rows, failed.UID)
	}
	recovery.requireNoWrites(start, "recovery")

	// The same configuration and inputs replace it.
	recovery.requireFailedInputs(config, vars)
	start = recovery.recorder.mark()
	_, plan = recovery.plan("replace", 0)
	recovery.requireActions("plan after recovering the failed cluster", plan, "delete+create")
	recovery.requireNoWrites(start, "plan after recovering the failed cluster")
	recovery.applyExpect("replace", 0)
	recovery.requireReplacementOrder(start)
	created := recovery.observe()
	uid := created.UID
	recovery.requireNewCreate(failed.UID, created)
	recovery.checkState(uid, "active")
	recovery.requireCreateStatuses(0, http.StatusCreated, http.StatusCreated)
	recovery.destroy(uid)
}

func checkKeptClusterAdoption(t *testing.T, id, behavior, timeout string, failed bool) {
	t.Helper()
	path := clusterAPIPath(id)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	c := newCLIRun(t)
	c.write(importedFailed(id, behavior, fmt.Sprintf("  create_token = %q\n", id+"-token")+keepCreate+
		fmt.Sprintf("  timeouts { create = %q }\n", timeout)))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	tags := fakeTags(t, path)
	c.must("state", "rm", clusterType+".test")
	out, code := c.runCode("apply", "-auto-approve", "-no-color")
	if code != 1 {
		t.Fatalf("taking over the unfinished cluster exited %d, want 1:\n%s", code, out)
	}
	if failed {
		mustSay(t, "failed takeover", out, "The cluster's create failed", "the next plan replaces it")
		assertCreateOutcome(t, c, id, "failed", true)
	} else {
		mustSay(t, "unsettled takeover", out, "Could not finish taking over the cluster", "No state was recorded and nothing was deleted", "Apply again with the same create token")
		requireNoManagedState(t, c)
		// Only an explicit import can authorize cleanup of this never-settling cluster.
		c.must("import", clusterType+".test", accRegion+"/"+accProject+"/"+id)
		assertCreateOutcome(t, c, id, "creating", false)
	}
	if got := fakeUID(t, path); got != uid {
		t.Fatalf("the adopting apply changed the cluster UID from %q to %q", uid, got)
	}
	if got := fakeTags(t, path); !maps.Equal(got, tags) {
		t.Fatalf("the adopting apply changed the tags from %v to %v", tags, got)
	}
	c.must("destroy", "-auto-approve")
	if status, _, err := readFake(path); status != http.StatusNotFound || err != nil {
		t.Fatalf("destroy left the adopted cluster reading HTTP %d, %v", status, err)
	}
}
