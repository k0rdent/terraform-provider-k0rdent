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
	c, original, replacement := clusterReplacedOutsideTerraform(t, name)

	warn := fmt.Sprintf("The cluster %q is another cluster now", name)
	unchanged := clusterWrites(t, object)
	mustSay(t, "plan", c.must("plan"), warn, original, replacement, "1 to add, 0 to change, 0 to destroy",
		"Run `terraform plan` before a destroy and look for this warning", "Known limitations")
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
	c.must("import", clusterAddr, name)
	if got := c.holds(clusterAddr, object); got != replacement {
		t.Fatalf("import recorded UID %q, want the replacement %q", got, replacement)
	}
	c.deletesOnce(object)
}

func TestAccCluster_ReusedIDRefreshOnlyBeforeImport(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces a cluster outside Terraform")
	const name = "cluster-reused-id-refresh-only"
	object := clusterAPIPath(name)
	c, original, replacement := clusterReplacedOutsideTerraform(t, name)
	unchanged := clusterWrites(t, object)
	mustSay(t, "plan", c.must("plan"), original, replacement)
	c.step("import before saving the state refresh", 1, "Resource already managed", "import", clusterAddr, name)
	c.must("apply", "-refresh-only", "-auto-approve")
	requireNoManagedState(t, c)
	c.must("import", clusterAddr, name)
	if got := c.holds(clusterAddr, object); got != replacement {
		t.Fatalf("import recorded UID %q, want the replacement %q", got, replacement)
	}
	unchanged("plan, refresh-only apply, and import")
	c.deletesOnce(object)
}

func TestAccCluster_ReusedIDTargetedRecovery(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it replaces a cluster outside Terraform")
	for _, tc := range []struct {
		name    string
		removed bool
	}{
		{name: "current"},
		{name: "removed", removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkReusedIDTargetedRecovery(t, "acc-reused-id-"+tc.name, tc.removed)
		})
	}
}

func checkReusedIDTargetedRecovery(t *testing.T, name string, removed bool) {
	t.Helper()
	b, next := clusterWithDeposedCopy(t, name)
	c := b.cliRun
	current := createOutcomeConfig(next, "", replacesLast)
	if removed {
		current = ""
		c.write(current)
	}
	object, nextObject := clusterAPIPath(name), clusterAPIPath(next)
	nextUID := fakeUID(t, nextObject)
	replacement := replaceSeededCluster(t, name, "")
	if replacement == b.uid {
		t.Fatal("the external replacement reused the original UID")
	}
	unchanged := clusterWrites(t, object)
	nextUnchanged := clusterWrites(t, nextObject)
	mustSay(t, "plan", c.must("plan"), b.uid, replacement, "Known limitations")
	guide, err := os.ReadFile("../../docs/guides/known-limitations.md")
	if err != nil {
		t.Fatal(err)
	}
	mustSay(t, "the guide", string(guide), "Add a temporary cluster resource block at an address of its own",
		"`terraform import '<recovery address>' '<id>'`", "`terraform destroy -target='<recovery address>'`",
		"Remove the temporary block")

	block := strings.Replace(importedFailed(name, "replacement", ""), `"test" {`, `"recovery" {`, 1)
	address := clusterType + ".recovery"
	c.write(current + block)
	c.must("import", address, name)
	if got := c.holds(address, object); got != replacement {
		t.Fatalf("import recorded UID %q, want %q", got, replacement)
	}
	unchanged("plan and import")
	c.deletesOnce(object, "-target="+address)
	c.write(current)
	rows := c.rowsAt(clusterAddr)
	if len(rows) == 0 || rows[0].deposed || rows[0].uid != nextUID || fakeUID(t, nextObject) != nextUID {
		t.Fatalf("the current cluster changed from UID %q or state lost its row: %v", nextUID, rows)
	}
	nextUnchanged("plan, import, and targeted destroy")
}

func clusterReplacedOutsideTerraform(t *testing.T, name string) (*cliRun, string, string) {
	t.Helper()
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
	return c, original, replacement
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
