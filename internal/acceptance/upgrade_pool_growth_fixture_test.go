package acceptance

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

var syntheticPoolGrowthBuild cliProviderBuild

// These tests exercise recovery against a fake that can create pools
// during an upgrade. Only their provider build permits planning for it.
func newSyntheticPoolGrowthRun(t *testing.T, name string) *poolRun {
	t.Helper()
	c := newCLIRunWithConfig(t, func() string {
		t.Helper()
		dir, err := syntheticPoolGrowthBuild.get(func(bin string) error {
			pkg := reflect.TypeFor[provider.Settings]().PkgPath()
			return buildCLIProviderBinary(bin, " -X "+pkg+".linkedSyntheticUpgradePoolGrowth=true")
		})
		if err != nil {
			t.Fatal(err)
		}
		return devOverridesRC(t, dir)
	})
	return &poolRun{t: t, tr: newLifecycleTraceOf(t, name, c, endpoint), name: name}
}

// poolGrowthConfig opts into a synthetic change to the pool set so tests can
// exercise that readback. The platform and unmarked fake upgrades keep the
// cluster's existing pools.
func poolGrowthConfig(name, ref string, workers int) string {
	return strings.Replace(poolConfig(name, ref, workers), "  cluster_type", "  display_name = \"fake-upgrade-adds-pools\"\n  cluster_type", 1)
}

func TestAccCluster_UpgradeRefusesAMissingPoolBeforeWriting(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, tc := range []struct {
		name             string
		version, workers int
	}{
		{"one_step", 2, 4},
		{"two_steps_with_shrink", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := fmt.Sprintf("acc-upgrade-missing-pool-%d", tc.version)
			version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
			object := clusterAPIPath(id)
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			initial := poolConfig(id, version(1), 4)
			c.write(initial)
			c.must("apply", "-auto-approve")
			destroyed := false
			t.Cleanup(func() {
				if !destroyed {
					c.write(initial)
					c.must("destroy", "-auto-approve")
				}
			})
			before := platformRow(t, object)
			c.write(editedObject(clusterType, id, version(tc.version),
				fmt.Sprintf("workers = { node_count = %d }, system = { node_count = 1 }", tc.workers),
				`display_name = "renamed"`))
			out, code := c.runCode("plan", "-detailed-exitcode", "-out=upgrade.tfplan")
			if code != 2 {
				t.Fatalf("upgrade plan exited %d, want 2:\n%s", code, out)
			}
			mustSay(t, "upgrade plan", out, "Warning: Cannot move the cluster", "can't add node pool", "`terraform destroy` isn't affected")

			sentNothing := c.sendsNothingTo(object)
			for _, args := range [][]string{{"apply", "upgrade.tfplan"}, {"apply", "-auto-approve"}} {
				out, code = c.runCode(args...)
				if code != 1 {
					t.Errorf("%v exited %d, want 1:\n%s", args, code, out)
				}
				mustSay(t, "upgrade apply", out, "Error: Cannot move the cluster", "cannot add node pool", "This apply sent nothing")
			}
			sentNothing("the refused upgrade")
			if after := platformRow(t, object); !reflect.DeepEqual(after, before) {
				t.Errorf("the refused upgrade changed the cluster from %v to %v", before, after)
			}
			requirePoolPlanExit(t, c, 2, "-destroy")
			c.must("destroy", "-auto-approve")
			destroyed = true
			requireNoManagedState(t, c)
		})
	}
}

func TestAccCluster_UpgradesWithAnUnmaterializedCatalogPool(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const id = "acc-upgrade-keep-pools"
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	c := newCLIRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	upstream := c.endpoint()
	c.write(poolConfig(id, version(1), 4))
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		c.addEnv(provider.EnvVar("ENDPOINT"), upstream)
		c.must("destroy", "-auto-approve")
		requireNoManagedState(t, c)
	})

	c.write(poolConfig(id, version(2), 2))
	c.must("apply", "-auto-approve")
	requirePoolPlanExit(t, c, 0)
	row := platformRow(t, clusterAPIPath(id))
	if row["clusterType"] != version(2) {
		t.Errorf("cluster is bound to %v, want %s", row["clusterType"], version(2))
	}
	const onlyWorkers = 3 // Two workers and the standalone control-plane node.
	if row["nodeCount"] != float64(onlyWorkers) {
		t.Errorf("cluster has %v nodes, want %d", row["nodeCount"], onlyWorkers)
	}
	pools, err := platformPools(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := pools["system"]; exists {
		t.Fatalf("the upgrade materialized the system pool: %v", pools)
	}

	// Once the cluster is on a version that lists the extra pool, another
	// upgrade still cannot treat an unreported pool as a real empty pool.
	proxyClusterRequestsTo(t, c, upstream, func(resp *http.Response) error {
		return editClusterRead(resp, version(2), func(row map[string]any) int {
			if pools, ok := row["nodePools"].([]any); ok {
				for _, raw := range pools {
					if pool := asObject(raw); pool["id"] == "system" {
						pool["nodeCountMin"], pool["nodeCountDefault"] = 0, 0
					}
				}
			}
			return http.StatusOK
		})
	}, nil)
	c.write(editedObject(clusterType, id, version(3), "workers = { node_count = 1 }, system = { node_count = 1 }", ""))
	sentNothing := c.sendsNothingTo(clusterAPIPath(id))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Errorf("upgrade apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "upgrade apply", out, "Error: Cannot move the cluster", "cannot add node pool", "This apply sent nothing")
	sentNothing("the refused upgrade")
}

func TestAccCluster_UpgradeChecksThePoolsAfterEachStep(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const name = "acc-upgrade-check-pools"
	version := func(n int) string { return boundsVersion("gpu-poolgrow", "eeeeeeee", n) }
	object := clusterAPIPath(name)
	p := newPoolRun(t, name)
	p.config(poolConfig(name, version(1), 2))
	p.must("apply", "-auto-approve")
	t.Cleanup(func() {
		p.tr.setEdit(nil)
		p.must("destroy", "-auto-approve")
	})
	p.config(editedObject(clusterType, name, version(3),
		`workers = { node_count = 2 }, "control-plane" = { node_count = 1 }`, ""))
	p.must("plan", "-out=upgrade.tfplan")
	p.tr.setEdit(func(resp *http.Response) error {
		return editClusterRead(resp, object, func(row map[string]any) int {
			if row["clusterType"] == version(2) {
				if pools, ok := row["nodePools"].([]any); ok {
					row["nodePools"] = slices.DeleteFunc(pools, func(pool any) bool {
						return asObject(pool)["id"] == "control-plane"
					})
				}
			}
			return http.StatusOK
		})
	})
	c := p.tr.c
	sentOnly := c.sendsOnly([]string{http.MethodPost + " " + object + "/upgrade"}, object)
	out, code := c.runCode("apply", "upgrade.tfplan")
	if code != 1 {
		t.Errorf("upgrade apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "upgrade apply", out, `reports no pool "control-plane"`)
	sentOnly("the upgrade with an omitted pool")
	mustSay(t, "recorded cluster", c.must("state", "show", clusterAddr),
		fmt.Sprintf("cluster_type_resolved = %q", version(2)))
}
