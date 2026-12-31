package acceptance

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccCluster_RecoveryRefusesMissingPoolBeforeRename(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-recovery-missing-pool-before-rename"
	object := clusterAPIPath(id)
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	config := func(ref string, pools, display, timeout string) string {
		return editedObject(clusterType, id, ref, pools,
			fmt.Sprintf("display_name = %q\n%s  timeouts { create = %q }", display, keepCreate, timeout))
	}
	c.write(config(version(1), "workers = { node_count = 4 }", createsSlowly, "2s"))
	c.must("apply", "-auto-approve")
	uid := assertCreateOutcome(t, c, id, "creating", false)
	c.write(config(version(3), "workers = { node_count = 4 }, system = { node_count = 1 }", "renamed", "90s"))
	c.must("plan", "-out=upgrade.tfplan")
	awaitFakeState(t, object, "active")
	originalName := createsSlowly + " " + holdsUpgrade
	if err := patchFake(object, fmt.Sprintf(`{"displayName":%q}`, originalName)); err != nil {
		t.Fatal(err)
	}

	// Start the external upgrade after recovery sees the cluster active.
	// Hold it across the pool reads so apply has to wait for the result.
	var reads, activeReads, updatingReads atomic.Int32
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, object, func(row map[string]any) int {
			if reads.Add(1) <= 5 {
				row["state"] = "creating"
				return http.StatusOK
			}
			if row["state"] == "active" && activeReads.Add(1) == 3 {
				if err := postFake(object+"/upgrade", `{}`); err != nil {
					t.Error(err)
				}
			}
			if row["state"] == "updating" && updatingReads.Add(1) == 2 {
				if err := patchFake(object, fmt.Sprintf(`{"displayName":%q}`, createsSlowly)); err != nil {
					t.Error(err)
				}
				awaitFakeState(t, object, "active")
			}
			return http.StatusOK
		})
	})
	unsent := c.sendsNothingTo(object)
	out, code := c.runCode("apply", "upgrade.tfplan")
	unsent("the refused recovery")
	if code != 1 {
		t.Errorf("recovery exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "recovery apply", out, `cannot add node pool "system"`)
	if updatingReads.Load() != 2 {
		t.Errorf("apply saw %d updating reads, want 2", updatingReads.Load())
	}
	if row := platformRow(t, object); row["clusterType"] != version(2) || row["displayName"] != createsSlowly {
		t.Errorf("external upgrade left binding %q and name %q", row["clusterType"], row["displayName"])
	}
	assertClusterInstance(t, c, uid, "active", false)
	platformPoolsAre(t, object, map[string]int{"workers": 4})
}

func assertMissingPoolApply(t *testing.T, c *cliRun, object string, says string, args ...string) string {
	t.Helper()
	unsent := c.sendsNothingTo(object)
	out, code := c.runCode(args...)
	unsent("the refused apply")
	if code != 1 {
		t.Errorf("apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply", out, says)
	return out
}

func TestAccCluster_MissingPoolRecoveryCanOmitNodePool(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-missing-pool-omit-after-recovery"
	from, to := boundsVersion("gpu-poolgrow-skip", "aeaeaeae", 1), boundsVersion("gpu-poolgrow-skip", "aeaeaeae", 3)
	object := clusterAPIPath(id)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	config := func(ref, timeout, pools string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  cluster_type = %q
  display_name = %q
  %s
  timeouts { create = %q }
  %s
}
`, clusterType, id, ref, createsSlowly, keepCreate, timeout, pools)
	}
	c.write(config(from, "2s", ""))
	c.must("apply", "-auto-approve")
	uid := assertCreateOutcome(t, c, id, "creating", false)
	c.write(config(to, "90s", `node_pool = { system = { node_count = 1, labels = { role = "v3" } } }`))
	out := assertMissingPoolApply(t, c, object, `cannot add node pool "system"`, "apply", "-auto-approve")
	mustSay(t, "recovery advice", out, "Remove `node_pool[\"system\"]` from the configuration")
	mustNotSay(t, "state after refusal", c.must("state", "show", clusterAddr), `"system" =`, `"role" = "v3"`)
	c.write(config(to, "90s", ""))
	c.must("apply", "-auto-approve")
	assertClusterInstance(t, c, uid, "active", false)
	mustSay(t, "state after upgrade", c.must("state", "show", clusterAddr), fmt.Sprintf("cluster_type_resolved = %q", to))
	c.must("destroy", "-auto-approve")
}

func TestAccCluster_UpgradeMissingPoolAlreadyListed(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-upgrade-missing-listed-pool"
	object := clusterAPIPath(id)
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	c.write(poolConfig(id, version(1), 2))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.must("destroy", "-auto-approve") })
	c.write(poolConfig(id, version(2), 2))
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, object)
	c.write(editedObject(clusterType, id, version(3),
		`workers = { node_count = 2 }, system = { node_count = 1, labels = { role = "system" } }`, ""))
	const advice = "Remove `node_pool[\"system\"]` from the configuration to update this cluster."
	planned := c.must("plan", "-out=upgrade.tfplan")
	mustSay(t, "upgrade plan", planned, `An in-place upgrade can't add node pool "system".`,
		"A replacement can create the pool if the target ClusterType version lists it.", advice)
	assertMissingPoolApply(t, c, object, "If a pool stays missing, remove it from `node_pool`.", "apply", "upgrade.tfplan")

	c.write(poolConfig(id, version(3), 2))
	c.must("apply", "-auto-approve")
	assertClusterInstance(t, c, uid, "active", false)
	mustSay(t, "state after upgrade", c.must("state", "show", clusterAddr), fmt.Sprintf("cluster_type_resolved = %q", version(3)))
}
