package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func poolComputeCollection(kind string) string {
	return "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/" + kind
}

func requirePoolRequestCount(t *testing.T, api acceptanceAPI, owner, method, path string, want int) {
	t.Helper()
	got, err := fakeServedWith(api, owner, method, path)
	if err != nil || got != want {
		t.Errorf("fake served %d %s %s, want %d. Count error: %v", got, method, path, want, err)
	}
}

func requirePoolPlanError(t *testing.T, c *cliRun, summary string, detail ...string) {
	t.Helper()
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 1 {
		t.Errorf("plan exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "pool plan", out, append([]string{"Error: " + summary, "node_pool"}, detail...)...)
}

// poolErrorSource is what a pool error must show beyond its summary: the
// configuration line the CLI under test points at and, for a count error, the
// pool and the configured count. The count error's path is
// node_pool["workers"].node_count, or .size for an instance group. Terraform
// shows the line that sets it. OpenTofu 1.12 and 1.13 show the resource
// block's first line instead: they resolve a path to a pool, as the
// absent-pool error shows, but not to an attribute inside that pool's object.
func poolErrorSource(t *testing.T, kind, summary, pool, count, pools string) []string {
	t.Helper()
	if summary != "Node pool count is outside the ClusterType bounds" {
		return []string{pools}
	}
	source := pools
	if underOpenTofu(t) {
		source = fmt.Sprintf("resource %q \"test\" {", kind)
	}
	return []string{source, fmt.Sprintf("pool %q", pool), "The configured count is " + count + "."}
}

func poolBoundsConfig(kind, name, ref, pools string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool = {
    %s
  }
}
`, kind, name, ref, pools)
}

func TestAccCompute_PoolBoundsAtPlan(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct {
		resource, collection, count string
	}{
		{clusterType, "clusters", "node_count"},
		{instanceGroupType, "instance-groups", "size"},
	} {
		t.Run(kind.collection, func(t *testing.T) {
			t.Parallel()
			c, api, _, owner := newCatalogRun(t)
			catalog := "/v1/regions/" + accRegion + "/compute/cluster-types/"
			const minLowerV1 = "/versions/cccccccc-0000-4000-8000-000000000001"
			for _, tc := range []struct {
				name, ref, pool, count, typeName, version, summary, detail, source string
			}{
				{"below minimum", "gpu-minlower" + minLowerV1, "workers", "1", "gpu-minlower", "1",
					"Node pool count is outside the ClusterType bounds", "allows 2 to 8", "k0rdent_cluster_type_version"},
				{"above maximum", "cpu-general", "workers", "9", "cpu-general", "1",
					"Node pool count is outside the ClusterType bounds", "allows 1 to 8", "k0rdent_cluster_type"},
				{"zero below one", "cpu-general", "workers", "0", "cpu-general", "1",
					"Node pool count is outside the ClusterType bounds", "allows 1 to 8", "k0rdent_cluster_type"},
				{"unknown pool id", "cpu-general", "typo", "1", "cpu-general", "1",
					"Node pool is absent from the ClusterType", `lists these pools: "workers"`, "k0rdent_cluster_type"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					pools := fmt.Sprintf("%s = { %s = %s }", tc.pool, kind.count, tc.count)
					c.write(poolBoundsConfig(kind.resource, "acc-pool-bounds", catalog+tc.ref, pools))
					detail := append([]string{fmt.Sprintf("ClusterType %q", tc.typeName), "version " + tc.version, tc.detail, tc.source},
						poolErrorSource(t, kind.resource, tc.summary, tc.pool, tc.count, pools)...)
					if !strings.Contains(tc.ref, "/versions/") {
						detail = append(detail, "current version used for this plan")
					}
					requirePoolPlanError(t, c, tc.summary, detail...)
					requirePoolRequestCount(t, api, owner, http.MethodPost, poolComputeCollection(kind.collection), 0)
				})
			}
			t.Run("unknown count", func(t *testing.T) {
				pools := fmt.Sprintf("workers = { %s = tonumber(terraform_data.count.output) }", kind.count)
				c.write(poolBoundsConfig(kind.resource, "acc-pool-unknown", catalog+"cpu-general", pools) + `
resource "terraform_data" "count" {
  input = 9
}
`)
				out, code := c.runCode("plan", "-detailed-exitcode")
				if code != 2 {
					t.Errorf("plan with an unknown count exited %d, want 2:\n%s", code, out)
				}
				mustSay(t, "unknown count", out, kind.count+" = (known after apply)")
				requirePoolRequestCount(t, api, owner, http.MethodPost, poolComputeCollection(kind.collection), 0)
			})
		})
	}
}

func TestAccCompute_ExistingPoolBoundsAtPlan(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct {
		resource, collection, count string
	}{
		{clusterType, "clusters", "node_count"},
		{instanceGroupType, "instance-groups", "size"},
	} {
		t.Run(kind.collection, func(t *testing.T) {
			t.Parallel()
			c, api, _, owner := newCatalogRun(t)
			// The display name edit only exercises the unchanged pool guard.
			c.addEnv(testmatrix.RecordEnv, "")
			head := "/v1/regions/" + accRegion + "/compute/cluster-types/cpu-general"
			bound := head + "/versions/55555555-5555-5555-5555-555555555555"
			var tightened atomic.Bool
			proxyClusterRequestsTo(t, c, api.endpoint, func(resp *http.Response) error {
				if !tightened.Load() {
					return nil
				}
				return editClusterRead(resp, bound, func(row map[string]any) int {
					return setFirstPoolMinimum(t, row, 3)
				})
			}, nil)

			const name = "acc-existing-pool-bounds"
			config := func(count int) string {
				return poolBoundsConfig(kind.resource, name, head, fmt.Sprintf("workers = { %s = %d }", kind.count, count))
			}
			c.write(config(1))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			requirePoolPlanExit(t, c, 0, "-refresh-only")
			tightened.Store(true)
			initialReads, err := fakeServedWith(api, owner, http.MethodGet, bound)
			if err != nil {
				t.Fatal(err)
			}

			// An unrelated edit still leaves the old count of 1 in place.
			c.write(strings.Replace(config(1), "  node_pool", "  display_name = \"Pool stays unchanged\"\n  node_pool", 1))
			requirePoolPlanExit(t, c, 2)
			requirePoolRequestCount(t, api, owner, http.MethodGet, bound, initialReads)

			// Refresh-only ignores the newly configured count, then a normal
			// plan checks it against the live binding, even with an unpinned input.
			c.write(config(2))
			requirePoolPlanExit(t, c, 0, "-refresh-only")
			requirePoolRequestCount(t, api, owner, http.MethodGet, bound, initialReads)
			out, code := c.runCode("plan", "-detailed-exitcode")
			if code != 2 {
				t.Errorf("plan exited %d, want 2:\n%s", code, out)
			}
			mustSay(t, "pool plan", out, "Warning: "+poolBoundsSummary, "allows 3 to 8",
				"The configured count is 2.", "k0rdent_cluster_type_version", "`terraform destroy` isn't affected")
			requirePoolRequestCount(t, api, owner, http.MethodGet, bound, initialReads+1)
			c.write(config(1))
			requirePoolPlanExit(t, c, 2, "-destroy")
			c.must("destroy", "-auto-approve")
			requirePoolRequestCount(t, api, owner, http.MethodGet, bound, initialReads+1)
			requirePoolRequestCount(t, api, owner, http.MethodPost, poolComputeCollection(kind.collection), 1)
		})
	}
}

func requirePoolPlanExit(t *testing.T, c *cliRun, want int, mode ...string) {
	t.Helper()
	args := append([]string{"plan", "-detailed-exitcode"}, mode...)
	if out, code := c.runCode(args...); code != want {
		t.Fatalf("%v exited %d, want %d:\n%s", args, code, want, out)
	}
}

func TestAccCompute_PoolCatalogReadOnce(t *testing.T) {
	t.Parallel()
	c, api, _, owner := newCatalogRun(t)
	ref := "/v1/regions/" + accRegion + "/compute/cluster-types/cpu-general"
	config := poolBoundsConfig(clusterType, "acc-catalog-cluster", ref, "workers = { node_count = 1 }") +
		poolBoundsConfig(instanceGroupType, "acc-catalog-group", ref, "workers = { size = 1 }")
	c.write(config)
	requirePoolPlanExit(t, c, 2)
	requirePoolRequestCount(t, api, owner, http.MethodGet, ref, 1)

	c.write(`
data "k0rdent_cluster_type" "cpu" {
  id = "cpu-general"
}
` + strings.ReplaceAll(config, fmt.Sprintf("%q", ref), "data.k0rdent_cluster_type.cpu.self_link"))
	requirePoolPlanExit(t, c, 2)
	requirePoolRequestCount(t, api, owner, http.MethodGet, ref, 2)
}

func setFirstPoolMinimum(t *testing.T, row map[string]any, minimum int) int {
	t.Helper()
	pools, ok := row["nodePools"].([]any)
	if !ok || len(pools) == 0 {
		t.Errorf("catalog response has no node pools: %v", row["nodePools"])
		return http.StatusBadGateway
	}
	pool, ok := pools[0].(map[string]any)
	if !ok {
		t.Errorf("catalog response has an invalid first node pool: %v", pools[0])
		return http.StatusBadGateway
	}
	pool["nodeCountMin"] = minimum
	return http.StatusOK
}
