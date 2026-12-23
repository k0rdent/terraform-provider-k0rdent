package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

var poolBoundsCatalog = "/v1/regions/" + accRegion + "/compute/cluster-types/"
var minRaiseV1 = poolBoundsCatalog + "gpu-minraise/versions/bbbbbbbb-0000-4000-8000-000000000001"
var minRaiseV2 = poolBoundsCatalog + "gpu-minraise/versions/bbbbbbbb-0000-4000-8000-000000000002"

const poolBoundsSummary = "Node pool count is outside the ClusterType bounds"

func checkReplacementPoolBounds(t *testing.T, kind, pools, ref, version, bounds string) {
	t.Helper()
	c, _, _, _ := newCatalogRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	config := func(ref string) string {
		return strings.NewReplacer(
			"\n  id           =", "\n  id            =",
			"\n  cluster_type =", "\n  cluster_type  =",
			"\n  node_pool", "\n  allow_replace = true\n  node_pool",
		).Replace(poolBoundsConfig(kind, "acc-replacement-bounds", ref, pools))
	}
	initial := config(minRaiseV1)
	c.write(initial)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	t.Cleanup(func() { c.write(initial) })

	c.write(config(ref))
	requirePoolPlanError(t, c, poolBoundsSummary, version, bounds, "The configured count is 1",
		"first undo the `cluster_type` edit, or run `terraform destroy -refresh=false`")
}

func TestAccCompute_TaintWarnsWhenPoolEditWillNotFit(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct{ resource, count string }{
		{clusterType, "node_count"},
		{instanceGroupType, "size"},
	} {
		t.Run(kind.resource, func(t *testing.T) {
			t.Parallel()
			c, _, _, _ := newCatalogRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			config := func(count int) string {
				return poolBoundsConfig(kind.resource, "acc-tainted-pool", poolBoundsCatalog+"cpu-general",
					fmt.Sprintf("workers = { %s = %d }", kind.count, count))
			}
			c.write(config(1))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			t.Cleanup(func() { c.write(config(1)) })

			c.must("taint", kind.resource+".test")
			c.write(config(9))
			requirePoolPlanWarning(t, c, "allows 1 to 8", "The configured count is 9")
		})
	}
}

func TestAccCompute_ReplaceWarnsAgainstUnpinnedHead(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct{ resource, count string }{
		{clusterType, "node_count"},
		{instanceGroupType, "size"},
	} {
		t.Run(kind.resource, func(t *testing.T) {
			t.Parallel()
			c, api, _, _ := newCatalogRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			head := poolBoundsCatalog + "cpu-general"
			var newHead atomic.Bool
			proxyClusterRequestsTo(t, c, api.endpoint, func(resp *http.Response) error {
				if !newHead.Load() {
					return nil
				}
				return editClusterRead(resp, head, func(row map[string]any) int {
					row["version"] = 2
					row["versionId"] = "55555555-5555-5555-5555-555555555556"
					return setFirstPoolMinimum(t, row, 2)
				})
			}, nil)
			c.write(poolBoundsConfig(kind.resource, "acc-forced-replacement", head, "workers = { "+kind.count+" = 1 }"))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			newHead.Store(true)
			requirePoolPlanExit(t, c, 0)
			// Core suppresses warning-only diagnostics from its second plan
			// call for a replacement. Assert the diagnostic the provider sent.
			c.addEnv("TF_LOG_PROVIDER", "WARN")
			defer c.addEnv("TF_LOG_PROVIDER", "")
			out, code := c.runCode("plan", "-detailed-exitcode", "-replace="+kind.resource+".test")
			if code != 2 {
				t.Fatalf("replacement plan exited %d, want 2:\n%s", code, out)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "Response contains warning diagnostic") &&
					strings.Contains(line, poolBoundsSummary) {
					mustSay(t, "replacement diagnostic", line, "tf_rpc=PlanResourceChange",
						"version 2 (the current version used for this plan) allows 2 to 8",
						"The configured count is 1", "first undo the change that forces the replacement")
					return
				}
			}
			t.Errorf("replacement plan sent no pool bounds warning:\n%s", out)
		})
	}
}

func requirePoolPlanWarning(t *testing.T, c *cliRun, bounds, count string) {
	t.Helper()
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Errorf("replacement plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "replacement plan", out, "Warning: "+poolBoundsSummary, bounds, count,
		"first undo the change that forces the replacement, or run `terraform destroy -refresh=false`")
}
