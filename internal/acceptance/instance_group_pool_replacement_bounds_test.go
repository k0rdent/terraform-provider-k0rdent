package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccInstanceGroup_ReplacementChecksUnchangedPoolAgainstNewVersion(t *testing.T) {
	t.Parallel()
	checkReplacementPoolBounds(t, instanceGroupType, "workers = { size = 1 }", minRaiseV2,
		`ClusterType "gpu-minraise" version 2`, "allows 3 to 8")
}

func TestAccInstanceGroup_AdoptsUnmanagedPoolAtCurrentSize(t *testing.T) {
	t.Parallel()
	c, api, orphans, _ := newCatalogRun(t)
	c.addEnv(testmatrix.RecordEnv, "")
	head := poolBoundsCatalog + "adopt-current-size"
	if err := postFakeWith(api, strings.TrimSuffix(poolBoundsCatalog, "/"),
		`{"id":"adopt-current-size","networkSchema":{},"displayName":"Adopt","k8s":{"k0sVersion":"v1.35.0"},"nodePools":[
			{"id":"cpu","role":"worker","displayName":"CPU","nodeCountDefault":1},
			{"id":"gpu","role":"worker","displayName":"GPU","nodeCountDefault":1,"nodeCountMin":1}
		]}`); err != nil {
		t.Fatal(err)
	}
	keepCatalogFixture(t, api, orphans, head)
	status, body, err := api.readContext(t.Context(), head)
	var version struct{ VersionID string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &version) != nil || version.VersionID == "" {
		t.Fatalf("read catalog version: HTTP %d, %v\n%s", status, err, body)
	}
	bound := head + "/versions/" + version.VersionID
	var tightened atomic.Bool
	proxyClusterRequestsTo(t, c, api.endpoint, func(resp *http.Response) error {
		if !tightened.Load() {
			return nil
		}
		return editClusterRead(resp, bound, func(row map[string]any) int {
			pools, ok := row["nodePools"].([]any)
			if !ok {
				t.Errorf("catalog response has invalid node pools: %v", row["nodePools"])
				return http.StatusBadGateway
			}
			for _, entry := range pools {
				pool, ok := entry.(map[string]any)
				if !ok {
					t.Errorf("catalog response has an invalid node pool: %v", entry)
					return http.StatusBadGateway
				}
				if pool["id"] == "gpu" {
					pool["nodeCountMin"] = 2
				}
			}
			return http.StatusOK
		})
	}, nil)

	const name = "acc-adopt-current-size"
	initial := poolBoundsConfig(instanceGroupType, name, head, "cpu = { size = 1 }")
	c.write(initial)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	t.Cleanup(func() { c.write(initial) })
	c.must("apply", "-auto-approve", "-refresh-only")
	tightened.Store(true)

	c.write(poolBoundsConfig(instanceGroupType, name, head, "cpu = { size = 1 }, gpu = { size = 1 }"))
	requirePoolPlanExit(t, c, 2)
}
