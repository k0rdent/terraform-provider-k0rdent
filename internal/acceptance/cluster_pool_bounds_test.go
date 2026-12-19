package acceptance

import (
	"net/http"
	"testing"
)

func TestAccCluster_OmittedPoolWithoutDefault(t *testing.T) {
	t.Parallel()
	c, api, orphans, owner := newCatalogRun(t)
	catalog := "/v1/regions/" + accRegion + "/compute/cluster-types"
	if err := postFakeWith(api, catalog, `{"id":"required-count","networkSchema":{},"displayName":"Explicit count",
		"k8s":{"k0sVersion":"v1.35.0"},"nodePools":[
		{"id":"cpu","role":"worker","displayName":"CPU","nodeCountDefault":1},
		{"id":"gpu","role":"worker","displayName":"GPU","nodeCountMin":1}
	]}`); err != nil {
		t.Fatal(err)
	}
	catalogPath := catalog + "/required-count"
	keepCatalogFixture(t, api, orphans, catalogPath)
	c.write(poolBoundsConfig(clusterType, "acc-required-count", catalogPath, "cpu = { node_count = 1 }"))
	requirePoolPlanError(t, c, "Node pool requires an explicit count", "gpu", `ClusterType "required-count"`,
		"version 1", "allows at least 1", "k0rdent_cluster_type")
	requirePoolRequestCount(t, api, owner, http.MethodPost, poolComputeCollection("clusters"), 0)
}

func TestAccCluster_ReplacementChecksUnchangedPoolAgainstNewType(t *testing.T) {
	t.Parallel()
	newType := poolBoundsCatalog + "gpu-minlower/versions/cccccccc-0000-4000-8000-000000000001"
	checkReplacementPoolBounds(t, clusterType, "workers = { node_count = 1 }", newType,
		`ClusterType "gpu-minlower" version 1`, "allows 2 to 8")
}
