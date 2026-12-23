//go:build unix

package acceptance

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
)

func TestAccCluster_KeepsTheAdoptedObjectAcrossApplies(t *testing.T) {
	fakeOnly(t, "it checks that deposed cleanup leaves an adopted cluster")
	t.Parallel()
	for _, mode := range []string{"apply", "saved-plan"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			id := "acc-cluster-ownership-receipt-" + mode
			fields := fmt.Sprintf(`  id = %q
  cluster_type = %q
  allow_replace = true
  node_pool = {
    %q = { node_count = 1 }
    %q = { node_count = 1 }
  }
`, id, clusterTypeRef, accControlPlanePool, accWorkerPool)
			checkSplitDeposed(t, generatedCreateCase{
				name: "cluster", resource: clusterType, fields: fields,
				collection: generatedProjectPath + accProject + "/compute/clusters",
			}, mode, id)
		})
	}
}

func TestAccCluster_DeletesAnAdoptionThatStoppedWaiting(t *testing.T) {
	fakeOnly(t, "it keeps the adopted cluster creating until destroy")
	t.Parallel()
	checkKeptClusterAdoption(t, "acc-adopted-cluster-timeout", neverSettles, "1s", "creating", false)
}

func TestAccCluster_RotatesTheReceiptOfAnAdoptedFailedCluster(t *testing.T) {
	fakeOnly(t, "it keeps an adopted cluster the platform reports as failed")
	t.Parallel()
	checkKeptClusterAdoption(t, "acc-adopted-cluster-failed", createFails, "10s", "failed", true)
}

func TestAccCluster_RecoversFailedCreateAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the first create needs to stay in flight until the retry can watch it fail")
	p := newPipelineRun(t, "lost-failed", false)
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
	receipt := original.Tags[receiptTag]
	if original.Tags[createTokenKey] != p.token || receipt == "" {
		t.Fatal("the accepted create did not leave its token and receipt on the cluster")
	}

	recovery := p.freshWorkingDirectory()
	recovery.requireFailedInputs(config, vars)
	start := p.recorder.mark()
	_, plan := recovery.plan("recover", 0)
	recovery.requireActions("empty-state recovery", plan, "create")
	recovery.failedKeyedChange(plan)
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
	recovery.requireOnlyActivePostcondition("recovery", out)
	mustSay(t, "recovery", out, "its create token matches")
	failed := recovery.originalTimedFailure(&initial)
	held := recovery.checkState(failed.UID, "failed", true)
	if claimed := failed.Tags[receiptTag]; failed.Tags[createTokenKey] != p.token || claimed == "" || claimed == receipt ||
		held.attributes.ReceiptDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(claimed))) {
		t.Fatal("recovery did not record the rotated receipt for the original cluster and token")
	}
	recovery.requireWrites(start, "recovery", pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK})

	// Keep the recovered UID and plan to wait for the failed cluster.
	start = recovery.recorder.mark()
	recovery.planTimedFailureWait("claimed-failure", failed.UID)
	recovery.requireNoWrites(start, "plan after recovering the failed cluster")
	recovery.requireCreates(1)
	recovery.destroy(1, failed.UID)

	recovery.requireFailedInputs(config, vars)
	uid := recovery.create(true)
	if uid == failed.UID {
		t.Fatal("the new create reused the destroyed cluster's UID")
	}
	recovery.requireCreateStatuses(0, http.StatusCreated, http.StatusCreated)
	recovery.destroy(1, uid)
}

func checkKeptClusterAdoption(t *testing.T, id, behavior, timeout, state string, rotates bool) {
	t.Helper()
	const receiptTag = "terraform-provider-k0rdent/create-receipt"
	path := clusterAPIPath(id)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	c := newCLIRun(t)
	c.write(importedFailed(id, behavior, fmt.Sprintf("  create_token = %q\n", id+"-token")+keepCreate+
		fmt.Sprintf("  timeouts { create = %q }\n", timeout)))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	oldReceipt := fakeTags(t, path)[receiptTag]
	if oldReceipt == "" {
		t.Fatal("the original create left no receipt")
	}
	c.must("state", "rm", clusterType+".test")
	if rotates {
		c.must("apply", "-auto-approve")
	} else {
		out, code := c.runCode("apply", "-auto-approve", "-no-color")
		if code != 1 {
			t.Fatalf("unsettled claim exited %d, want refusal:\n%s", code, out)
		}
		mustSay(t, "unsettled claim", out, "No new state row was recorded", "Retry the same create after the cluster settles")
		requireNoManagedState(t, c)
		// Only an explicit import can authorize cleanup of this never-settling cluster.
		c.must("import", clusterType+".test", accRegion+"/"+accProject+"/"+id)
	}
	assertCreateOutcome(t, c, id, state, false)
	if got := fakeUID(t, path); got != uid {
		t.Fatalf("the adopting apply changed the cluster UID from %q to %q", uid, got)
	}
	if got := fakeTags(t, path)[receiptTag]; got == "" || (got != oldReceipt) != rotates {
		t.Fatalf("receipt changed from %q to %q, expected rotation=%t", oldReceipt, got, rotates)
	}
	c.must("destroy", "-auto-approve")
	if status, _, err := readFake(path); status != http.StatusNotFound || err != nil {
		t.Fatalf("destroy left the adopted cluster reading HTTP %d, %v", status, err)
	}
}
