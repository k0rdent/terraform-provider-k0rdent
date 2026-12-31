package acceptance

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccCluster_UpgradeRefusesAnAbsentEmptyPool(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, mode := range []string{"update", "takeover"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkUpgradeWithAbsentEmptyPool(t, mode)
		})
	}
}

func checkUpgradeWithAbsentEmptyPool(t *testing.T, mode string) {
	t.Helper()
	id := "acc-upgrade-empty-pool-" + mode
	object := clusterAPIPath(id)
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	const token = `create_token = "upgrade-claim-empty-pool"`
	c.write(editedObject(clusterType, id, from, "workers = { node_count = 4 }", token))
	c.must("apply", "-auto-approve")
	if mode == "takeover" {
		c.must("state", "rm", clusterAddr)
	}
	before := platformRow(t, object)
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, to, func(row map[string]any) int {
			pools, ok := row["nodePools"].([]any)
			if !ok {
				t.Error("the target version returned no node pools")
				return http.StatusBadGateway
			}
			for _, raw := range pools {
				if pool := asObject(raw); pool["id"] == "system" {
					pool["nodeCountMin"] = 0
					pool["taints"] = []any{map[string]string{"key": "role", "value": "system", "effect": "NoSchedule"}}
					return http.StatusOK
				}
			}
			t.Error("the target version returned no system pool")
			return http.StatusBadGateway
		})
	})
	c.write(editedObject(clusterType, id, to, "workers = { node_count = 2 }, system = { node_count = 0 }",
		token+"\n  "+`display_name = "renamed"`))
	sentNothing := c.sendsNothingTo(object)
	out, code := c.runCode("apply", "-auto-approve")
	sentNothing("the refused " + mode)
	if code != 1 {
		t.Errorf("%s exited %d, want 1:\n%s", mode, code, out)
	}
	mustSay(t, mode, out, "cannot add node pool")
	if after := platformRow(t, object); !reflect.DeepEqual(after, before) {
		t.Errorf("the %s changed the cluster from %v to %v", mode, before, after)
	}
	if mode == "takeover" {
		requireNoManagedState(t, c)
	} else {
		requirePoolPlanExit(t, c, 2, "-destroy")
		c.must("destroy", "-auto-approve")
	}
}

func TestAccCluster_UpgradeWaitsForAKeptCreateWithSparseReads(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, when := range []string{"before-plan", "after-plan", "updating"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			checkUpgradeWithSparseReads(t, when)
		})
	}
}

func TestAccCluster_UpgradeWaitsForUpdatingWithSparseReads(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	checkUpgradeWithSparseReads(t, "active-before-plan")
}

func checkUpgradeWithSparseReads(t *testing.T, when string) {
	t.Helper()
	id := "acc-upgrade-kept-sparse-" + when
	object := clusterAPIPath(id)
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	kept := when != "active-before-plan"
	workers, target, sparseState := 2, 3, "creating"
	if when == "updating" || !kept {
		workers, sparseState = 4, "updating"
	}
	if !kept {
		target = 2
	}
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	config := func(n int, timeout string) string {
		return editedObject(clusterType, id, version(n), fmt.Sprintf("workers = { node_count = %d }", workers),
			fmt.Sprintf("display_name = %q\n%s  timeouts { create = %q }", createsSlowly, keepCreate, timeout))
	}
	var uid string
	if kept {
		c.write(config(1, "2s"))
		out := c.must("apply", "-auto-approve")
		mustSay(t, "kept create", out, "is still being created")
		uid = assertCreateOutcome(t, c, id, "creating", false)
	} else {
		c.write(config(1, "90s"))
		c.must("apply", "-auto-approve")
		uid = fakeUID(t, object)
	}

	var omitWorkers atomic.Bool
	var sparseReads atomic.Int32
	omitWorkers.Store(when == "before-plan")
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, object, func(row map[string]any) int {
			if pools, ok := row["nodePools"].([]any); omitWorkers.Load() && row["state"] == sparseState && ok {
				kept := slices.DeleteFunc(pools, func(pool any) bool {
					return asObject(pool)["id"] == "workers"
				})
				if len(kept) < len(pools) {
					if sparseReads.Add(1) == 7 && sparseState == "updating" {
						if err := patchFake(object, fmt.Sprintf(`{"displayName":%q}`, createsSlowly)); err != nil {
							t.Error(err)
						}
					}
				}
				row["nodePools"] = kept
			}
			return http.StatusOK
		})
	})
	c.write(config(target, "90s"))
	upgrade := http.MethodPost + " " + object + "/upgrade"
	out := c.must("plan", "-out=upgrade.tfplan")
	mustNotSay(t, "upgrade plan", out, "add node pool")
	writes := []string{upgrade, upgrade}
	if sparseState == "updating" {
		awaitFakeState(t, object, "active")
		if err := patchFake(object, fmt.Sprintf(`{"displayName":%q}`, createsSlowly+" "+holdsUpgrade)); err != nil {
			t.Fatal(err)
		}
		if err := postFake(object+"/upgrade", `{}`); err != nil {
			t.Fatal(err)
		}
		writes = []string{upgrade}
		if !kept {
			writes = nil
		}
	}
	sentOnly := c.sendsOnly(writes, object)
	omitWorkers.Store(true)
	out, code := c.runCode("apply", "upgrade.tfplan")
	sentOnly("the resumed upgrade")
	if sparseReads.Load() == 0 {
		t.Errorf("the proxy never omitted workers from a cluster in state %q", sparseState)
	}
	if code != 0 {
		t.Fatalf("resumed upgrade exited %d, want 0:\n%s", code, out)
	}
	assertClusterInstance(t, c, uid, "active", false)
	platformPoolsAre(t, object, map[string]int{"workers": workers})
	mustSay(t, "recorded cluster", c.must("state", "show", clusterAddr),
		fmt.Sprintf("cluster_type_resolved = %q", version(target)))
	c.must("destroy", "-auto-approve")
}

func TestAccCluster_UpgradeKeepsVersionKnownForDependentCount(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, scenario := range []string{"late-workers", "missing-system"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			checkUpgradeWithVersionDependentCount(t, scenario)
		})
	}
}

func checkUpgradeWithVersionDependentCount(t *testing.T, scenario string) {
	t.Helper()
	id := "acc-upgrade-dependent-" + scenario
	object := clusterAPIPath(id)
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	dependent := fmt.Sprintf(`
resource "terraform_data" "dependent" {
  count = %s.kubernetes_version != "" ? 1 : 0
}
`, clusterAddr)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	initial := poolConfig(id, from, 2)
	c.write(initial)
	c.must("apply", "-auto-approve")
	before := initial + dependent
	c.write(before)
	destroyed := false
	t.Cleanup(func() {
		if !destroyed {
			c.write(before)
			c.must("destroy", "-auto-approve")
		}
	})
	c.must("apply", "-auto-approve")

	pools, extra := "workers = { node_count = 2 }, system = { node_count = 1 }", ""
	if scenario == "late-workers" {
		to = boundsVersion("gpu-poolgrow", "eeeeeeee", 3)
		pools = "workers = { node_count = tonumber(terraform_data.target.output) }"
		extra = "\nresource \"terraform_data\" \"target\" { input = 3 }\n"
	}
	c.write(editedObject(clusterType, id, to, pools, "") + dependent + extra)
	out, code := c.runCode("plan", "-detailed-exitcode", "-destroy")
	if code != 2 {
		t.Errorf("destroy plan exited %d, want 2:\n%s", code, out)
	}
	planned := c.must("plan", "-out=upgrade.tfplan")
	if scenario == "late-workers" {
		mustSay(t, "upgrade plan with a late count", planned, "This plan upgrades the cluster in 2 steps")
		c.must("apply", "upgrade.tfplan")
		mustSay(t, "recorded cluster", c.must("state", "show", clusterAddr),
			fmt.Sprintf("cluster_type_resolved = %q", to))
		platformPoolsAre(t, object, map[string]int{"workers": 3})
	} else {
		sentNothing := c.sendsNothingTo(object)
		out, code := c.runCode("apply", "upgrade.tfplan")
		sentNothing("the upgrade with a missing pool")
		if code != 1 {
			t.Errorf("upgrade exited %d, want 1:\n%s", code, out)
		}
		mustSay(t, "upgrade apply", out, "Error: Cannot move the cluster", "cannot add node pool")
		mustNotSay(t, "upgrade apply", out, "Provider produced inconsistent final plan")
	}
	c.must("destroy", "-auto-approve")
	destroyed = true
	requireNoManagedState(t, c)
}

func TestAccCluster_UpgradeRefusesAnAbsentPoolWithALateCount(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, latePool := range []string{"workers", "system"} {
		t.Run(latePool, func(t *testing.T) {
			t.Parallel()
			id := "acc-upgrade-late-" + latePool
			object := clusterAPIPath(id)
			from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			c.write(poolConfig(id, from, 2))
			c.must("apply", "-auto-approve")
			t.Cleanup(func() { c.must("destroy", "-auto-approve") })
			workers, system, late := "2", "1", "2"
			if latePool == "workers" {
				workers = "tonumber(terraform_data.target.output)"
			} else {
				system, late = "tonumber(terraform_data.target.output)", "1"
			}
			c.write(editedObject(clusterType, id, to,
				fmt.Sprintf("workers = { node_count = %s }, system = { node_count = %s }", workers, system),
				`display_name = "renamed"`) + fmt.Sprintf("\nresource \"terraform_data\" \"target\" { input = %s }\n", late))
			planned := c.must("plan", "-out=upgrade.tfplan")
			mustSay(t, "upgrade plan with a late count", planned, "Warning: Cannot move the cluster",
				"An in-place upgrade can't add node pool \"system\".", "Terraform can delete dependents")
			sentNothing := c.sendsNothingTo(object)
			out, code := c.runCode("apply", "upgrade.tfplan")
			sentNothing("the upgrade with a late count")
			if code != 1 {
				t.Errorf("upgrade exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "upgrade apply", out, "Error: Cannot move the cluster", "cannot add node pool")
			mustNotSay(t, "upgrade apply", out, "Provider produced inconsistent final plan")
		})
	}
}

func TestAccCluster_UpgradeMissingPoolWarnsForUpdateAndReplacement(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, mode := range []string{"in-place", "forced", "tainted", "in-place-labelled", "forced-labelled"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkUpgradeMissingPoolWarning(t, mode)
		})
	}
}

func checkUpgradeMissingPoolWarning(t *testing.T, mode string) {
	t.Helper()
	id := "acc-upgrade-pool-warning-" + mode
	object := clusterAPIPath(id)
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	var token string
	if mode != "forced" && mode != "forced-labelled" {
		token = fmt.Sprintf("create_token = %q\n  ", id)
	}
	c.write(editedObject(clusterType, id, from, "workers = { node_count = 2 }", token))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.must("destroy", "-auto-approve") })
	uid := fakeUID(t, object)
	const workers = "workers = { node_count = 2 }"
	system := "system = { node_count = 1 }"
	mode, labelled := strings.CutSuffix(mode, "-labelled")
	if labelled {
		system = `system = { node_count = 1, labels = { role = "system" } }`
	}
	c.write(editedObject(clusterType, id, to, workers+", "+system, token+"allow_replace = true"))
	args := []string{"plan", "-out=upgrade.tfplan"}
	switch mode {
	case "forced":
		args = append(args, "-replace="+clusterAddr)
	case "tainted":
		c.must("taint", clusterAddr)
	}
	out := c.must(args...)
	mustSay(t, mode+" plan", out, "Warning: Cannot move the cluster",
		"An in-place upgrade can't add node pool \"system\".",
		"A replacement can create the pool if the target ClusterType version lists it.")
	mustNotSay(t, mode+" plan", out, "Apply refuses this create and sends nothing.")
	if labelled {
		mustNotSay(t, mode+" plan", out, "The apply refuses this in-place change")
		warnings := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
		if got := strings.Count(warnings, "A replacement can create the pool if the target ClusterType version lists it."); got != 2 {
			t.Errorf("the two warnings gave replacement advice %d times, want 2:\n%s", got, out)
		}
	}
	if mode == "in-place" {
		mustSay(t, "in-place plan", out, "0 to add, 1 to change, 0 to destroy")
		sentNothing := c.sendsNothingTo(object)
		applied, code := c.runCode("apply", "upgrade.tfplan")
		sentNothing("the in-place upgrade")
		if code != 1 {
			t.Errorf("upgrade exited %d, want 1:\n%s", code, applied)
		}
		summary := "Error: Cannot move the cluster"
		if labelled {
			summary = "Error: Labels and taints need an existing node pool"
		}
		mustSay(t, "in-place apply", applied, summary, "cannot add node pool")
		return
	}
	mustSay(t, "replacement plan", out, "1 to add, 0 to change, 1 to destroy")
	c.must("apply", "upgrade.tfplan")
	if got := fakeUID(t, object); got == uid {
		t.Errorf("replacement kept cluster UID %q", got)
	}
	pools, err := platformPools(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := pools["system"]; !exists {
		t.Errorf("replacement left pools %v, want a system pool", pools)
	}
}

func TestAccCluster_UpgradeRefusesAMissingPoolAfterExternalAdvance(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-upgrade-advanced-missing-pool"
	object := clusterAPIPath(id)
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	c.write(poolConfig(id, from, 2))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.must("destroy", "-auto-approve") })
	c.write(editedObject(clusterType, id, to, "workers = { node_count = 2 }, system = { node_count = 1 }",
		`display_name = "renamed"`))
	c.must("plan", "-out=upgrade.tfplan")
	if err := postFake(object+"/upgrade", `{}`); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, object, "active")
	before := platformRow(t, object)
	if before["clusterType"] != to {
		t.Fatalf("external upgrade reached %q, want %q", before["clusterType"], to)
	}
	sentNothing := c.sendsNothingTo(object)
	out, code := c.runCode("apply", "upgrade.tfplan")
	sentNothing("the saved upgrade after the external advance")
	if code != 1 {
		t.Errorf("upgrade exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "upgrade apply", out, "Error: Cannot move the cluster", `cannot add node pool "system"`)
	if after := platformRow(t, object); !reflect.DeepEqual(after, before) {
		t.Errorf("the refused upgrade changed the cluster from %v to %v", before, after)
	}
}

func TestAccCluster_UpgradeMissingLabelledPoolAdvice(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-upgrade-missing-labelled-pool"
	object := clusterAPIPath(id)
	from, to := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	c.write(poolConfig(id, from, 2))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { c.must("destroy", "-auto-approve") })
	uid := fakeUID(t, object)
	const workers = "workers = { node_count = 2 }"
	const rename = `display_name = "renamed"`
	c.write(editedObject(clusterType, id, to,
		workers+`, system = { node_count = 1, labels = { role = "system" } }`, rename))
	const advice = "Remove " + "`node_pool[\"system\"]`" + " from the configuration to update this cluster."
	planned := c.must("plan", "-out=upgrade.tfplan")
	mustSay(t, "upgrade plan", planned, "Warning: Cannot move the cluster", "Warning: Labels and taints",
		advice+" To keep the pool and its settings, create a separate cluster")
	if got := strings.Count(strings.Join(strings.Fields(strings.ReplaceAll(planned, "│", " ")), " "), advice); got != 2 {
		t.Errorf("the two plan warnings gave the same advice %d times, want 2:\n%s", got, planned)
	}
	mustNotSay(t, "upgrade plan", planned, "until this ClusterType upgrade adds it", "pool the upgrade adds")

	sentNothing := c.sendsNothingTo(object)
	applied, code := c.runCode("apply", "upgrade.tfplan")
	sentNothing("the upgrade with a missing labelled pool")
	if code != 1 {
		t.Errorf("upgrade exited %d, want 1:\n%s", code, applied)
	}
	mustSay(t, "upgrade apply", applied, advice, "This apply sent nothing")
	mustNotSay(t, "upgrade apply", applied, "until this ClusterType upgrade adds it", "set `cluster_type` back")

	c.write(editedObject(clusterType, id, to, workers, rename))
	c.must("apply", "-auto-approve")
	assertClusterInstance(t, c, uid, "active", false)
	mustSay(t, "recorded cluster", c.must("state", "show", clusterAddr),
		fmt.Sprintf("cluster_type_resolved = %q", to))
	if row := platformRow(t, object); row["displayName"] != "renamed" {
		t.Errorf("display name is %q, want renamed", row["displayName"])
	}
	platformPoolsAre(t, object, map[string]int{"workers": 2})
}
