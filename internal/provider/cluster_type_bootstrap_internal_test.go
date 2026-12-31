package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const legacyClusterTypeBootstrap = `{
  "id":"gpu-training", "status":"available", "version":4,
  "k8s":{"k0sVersion":"v1.34.1+k0s.0","controlPlane":{"bootstrapConfig":{
    "k0sConfig":{"storage":{"etcd":{"extraArgs":{"quota-backend-bytes":10737418240}}}}
  }}},
  "nodePools":[{"id":"workers","role":"worker","nodeCountMin":2,"nodeCountDefault":3,"nodeCountMax":8}]
}`

func TestClusterTypeDataSourceReadsLegacyBootstrap(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+testHeadRef, serveLegacyClusterType(t))
	client := testHandlerClient(t, mux)
	ds := &clusterTypeDataSource{dataSourceBase: dataSourceBase{meta: &Meta{Client: client, Region: "us-texas-1"}}}
	resp := readTestDataSource(t, ds, map[string]tftypes.Value{"id": str("gpu-training")})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var got clusterTypeModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if got.Version.ValueInt64() != 4 || got.K8sVersion.ValueString() != "v1.34.1+k0s.0" || len(got.NodePools) != 1 {
		t.Fatalf("unexpected data source state: %+v", got)
	}
	pool := got.NodePools[0]
	if pool.ID.ValueString() != "workers" || pool.NodeCountMin.ValueInt64() != 2 ||
		pool.NodeCountDefault.ValueInt64() != 3 || pool.NodeCountMax.ValueInt64() != 8 {
		t.Errorf("unexpected pool: %+v", pool)
	}
}

func TestClusterPlanChecksPoolBoundsWithLegacyBootstrap(t *testing.T) {
	const ref = "/v1/regions/test/compute/cluster-types/gpu-training"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ref, serveLegacyClusterType(t))
	mux.Handle("/", hardwarePlatform(t, "cluster").handler())
	url := claimAccessCase{}.server(t, mux).URL
	k := pendingKinds()["cluster"]
	set := k.plan(t, k.build(&Meta{}))
	set[nameClusterType] = str(ref)
	set[nameNodePool] = workersValue(9)
	run := newProtocolRun(t, url, clusterResourceSuffix, set, nil)
	_, errs := run.tryPlan(tftypes.NewValue(run.obj, nil), nil)
	if len(errs) != 1 {
		t.Fatalf("plan errors = %v, want one pool bounds error", errs)
	}
	containsAll(t, "pool bounds", errs[0], "Node pool count is outside the ClusterType bounds", "allows 2 to 8", "The configured count is 9.")
}

func serveLegacyClusterType(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeDraftResponse(t, w, legacyClusterTypeBootstrap)
	}
}
