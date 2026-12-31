package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Terraform drops the cluster's refresh warning before it prints the destroy plan.
// Since the original cluster is gone, the provider has no delete to warn on.
func TestAccCluster_ReusedIDDuringDestroyRefresh(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces a cluster outside Terraform")
	const name = "cluster-reused-id-destroy-refresh"
	object := clusterAPIPath(name)
	c := newCLIRun(t)
	c.write(importedFailed(name, "acceptance", ""))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { removeInterruptedReplacementFromFake(t, object) })
	original := fakeUID(t, object)
	replacement := replaceSeededCluster(t, name, "")
	if original == replacement {
		t.Fatal("the replacement has the original UID")
	}

	warn := fmt.Sprintf("The cluster %q is another cluster now", name)
	unchanged := clusterWrites(t, object)
	mustSay(t, "plan", c.must("plan"), warn, original, replacement, "1 to add, 0 to change, 0 to destroy")
	logPath := filepath.Join(t.TempDir(), "destroy.log")
	c.addEnv("TF_LOG", "TRACE")
	c.addEnv("TF_LOG_PATH", logPath)
	out := c.must("destroy", "-auto-approve")
	mustSay(t, "destroy", out, "No changes", "0 destroyed")
	if strings.Contains(out, warn) {
		t.Fatalf("the destroy retained the refresh warning:\n%s", out)
	}
	traceNoClusterChange(t, logPath)
	requireNoManagedState(t, c)
	unchanged("refresh and destroy")
	if got := fakeUID(t, object); got != replacement {
		t.Fatalf("destroy changed the replacement UID to %q, want %q", got, replacement)
	}
}

func traceNoClusterChange(t *testing.T, logPath string) {
	t.Helper()
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	refresh, teardown, found := strings.Cut(string(log), "Starting graph walk: walkPlanDestroy")
	if !found {
		t.Fatal("the trace has no destroy plan")
	}
	mustSay(t, "refresh trace", refresh, ": ReadResource", "is another cluster now", ": PlanResourceChange")
	for _, rpc := range []string{"ReadResource", "PlanResourceChange", "ApplyResourceChange"} {
		if strings.Contains(teardown, ": "+rpc) {
			t.Errorf("Core called %s during destroy after dropping the row", rpc)
		}
	}
	t.Log("The refresh called ReadResource and received the UID mismatch warning. Core started the destroy plan after dropping the row, with no further resource read, plan or apply RPC.")
}
