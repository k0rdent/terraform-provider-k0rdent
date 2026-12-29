package realapi

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestPoolWalkthroughPeak(t *testing.T) {
	cp := k0rdent.ClusterTypeNodePool{Id: "cp", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: new(int32(1))}
	worker := k0rdent.ClusterTypeNodePool{Id: "workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMax: new(int32(3)), NodeCountDefault: new(int32(0))}
	second := k0rdent.ClusterTypeNodePool{Id: "z-workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMax: new(int32(1)), NodeCountDefault: new(int32(0))}
	fixed := worker
	fixed.NodeCountMax = new(int32(1))
	largeDefault := second
	largeDefault.NodeCountDefault = new(int32(1))
	for _, tc := range []struct {
		name             string
		pools            []k0rdent.ClusterTypeNodePool
		hosts            bool
		budget, peak     int64
		grow, dual, skip bool
	}{
		{"grow peaks on one worker pool", []k0rdent.ClusterTypeNodePool{worker, cp}, false, 4, 3, true, false, false},
		{"host phase peaks at catalog defaults", []k0rdent.ClusterTypeNodePool{cp, worker, largeDefault}, true, 8, 5, true, true, false},
		{"create peaks with two fixed pools", []k0rdent.ClusterTypeNodePool{cp, fixed, second}, false, 4, 3, false, true, false},
		{"one worker fits the quota", []k0rdent.ClusterTypeNodePool{cp, worker, second}, false, 2, 2, false, false, false},
		{"base fits but no worker does", []k0rdent.ClusterTypeNodePool{cp, worker}, false, 1, 1, false, false, true},
		{"control plane only", []k0rdent.ClusterTypeNodePool{cp}, true, 4, 2, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlanPoolWalkthrough(tc.pools, true, tc.hosts, tc.budget)
			if got.Peak() != tc.peak || (got.Grown != 0) != tc.grow || (got.Secondary != "") != tc.dual || (got.Skip != "") != tc.skip {
				t.Fatalf("metadata layout = %+v, peak %d; want peak %d, growth %t, two pools %t, skip %t", got, got.Peak(), tc.peak, tc.grow, tc.dual, tc.skip)
			}
		})
	}
}

func TestHardwarePreflightPlansPoolCoverage(t *testing.T) {
	kubectlScript(t, "exit 0")
	t.Setenv("REAL_API_ORGANIZATION_ID", "org-demo")
	t.Setenv("REAL_API_NODE_BUDGET", "")
	for _, tc := range []struct {
		name, workers         string
		quota                 int
		wantSkip, wantRefusal bool
	}{
		{"no worker", "", 3, true, false},
		{"one worker", `,{"id":"workers","role":"worker","nodeCountDefault":0,"nodeCountMin":0,"nodeCountMax":4}`, 3, false, false},
		{"baseline exceeds quota", "", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPreflightLayout(t, tc.workers, tc.quota, tc.wantSkip, tc.wantRefusal)
		})
	}
}

func checkPreflightLayout(t *testing.T, workers string, quota int, wantSkip, wantRefusal bool) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, preflightLayoutReply(r.URL.Path, workers, quota))
	}))
	t.Cleanup(server.Close)
	var out bytes.Buffer
	results := filepath.Join(t.TempDir(), "results.txt")
	hw := hwRun{o: newOutput(&out, &out), endpoint: server.URL, region: "local", project: "demo", clusterType: "test-type",
		onSwitches: []string{"cluster", "instance_group"}, r: &tfRun{results: results}}
	err := hw.preflight(t.Context())
	if wantRefusal {
		if err == nil || !strings.Contains(err.Error(), "above the 1-node project budget") {
			t.Fatalf("preflight error = %v, expected baseline quota refusal", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	journal := readText(results)
	record := hw.recordBuild()["pool_metadata"]
	if strings.Contains(journal, "SKIP  pool metadata") != wantSkip || strings.HasPrefix(record, "skipped") != wantSkip {
		t.Fatalf("preflight skip = %q, record = %q, want skip %t", journal, record, wantSkip)
	}
	if !wantSkip && (hw.layout.Primary != "workers" || hw.layout.Grown != 2) {
		t.Fatalf("unexpected worker layout after preflight: %+v", hw.layout)
	}
}

func preflightLayoutReply(path, workers string, quota int) string {
	switch path {
	case "/v1/regions/global/auth/token":
		return `{"access_token":"token","token_type":"Bearer","expires_in":900}`
	case "/v1/regions":
		return `{"regions":[{"id":"local","type":"regional"}]}`
	case "/v1/regions/local/projects/demo/compute/clusters":
		return `{"clusters":[]}`
	case "/v1/regions/local/compute/cluster-types/test-type/versions":
		return `{"versions":[{"versionId":"v1","status":"available"}]}`
	case "/v1/regions/local/compute/cluster-types/test-type":
		return `{"versionId":"11111111-1111-1111-1111-111111111111","status":"available","nodePools":[{"id":"cp","role":"control-plane","nodeCountDefault":1,"nodeCountMin":1,"nodeCountMax":1}` + workers + `]}`
	case "/v1/regions/local/compute/cluster-types/test-type/versions/11111111-1111-1111-1111-111111111111":
		return preflightLayoutReply("/v1/regions/local/compute/cluster-types/test-type", workers, quota)
	case "/v1/regions/global/organizations/org-demo/projects/demo/quota":
		return fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","unit":"count","enforced":true,"overLimit":false,"limit":%[1]d,"used":0,"headroom":%[1]d,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org-demo","limit":%[1]d,"used":0,"headroom":%[1]d,"overLimit":false}]}]}`, quota)
	default:
		return `{}`
	}
}

func TestPublishedWalkthroughHasNoHarnessSwitches(t *testing.T) {
	for _, path := range []string{"examples/walkthrough/full/main.tf", "examples/walkthrough/full/outputs.tf",
		"examples/walkthrough/full/variables.tf",
		"docs/guides/walkthrough-hardware-full.md", "templates/guides/walkthrough-hardware-full.md.tmpl",
		"docs/guides/walkthrough-hardware-full-reference.md", "templates/guides/walkthrough-hardware-full-reference.md.tmpl"} {
		body := readText(filepath.Join("../..", path))
		if body == "" || strings.Contains(body, "pool_metadata") || strings.Contains(body, "pool_check_") {
			t.Errorf("%s missing or exposes a pool metadata harness switch", path)
		}
	}
}

func TestKindWalkthroughUsesCatalogPoolIDs(t *testing.T) {
	w := walkthroughRun{runner: &tfRun{env: testKindPoolCatalog(t, "test-type")}}
	w.pick.Region = "local"
	layout, err := w.kindMetadataLayout(t.Context(), "test-type")
	if err != nil || layout.Primary != "gpu-worker" || layout.Secondary != "system-worker" || layout.Grown != 2 {
		t.Fatalf("loaded fixture layout = %+v, %v, want the catalog pools gpu-worker and system-worker", layout, err)
	}
}

func testKindPoolCatalog(t *testing.T, clusterType string) []string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		const pools = `,{"id":"system-worker","role":"worker","nodeCountDefault":0,"nodeCountMin":0,"nodeCountMax":1},
{"id":"gpu-worker","role":"worker","nodeCountDefault":0,"nodeCountMin":0,"nodeCountMax":2}`
		path := strings.Replace(r.URL.Path, "/cluster-types/"+clusterType, "/cluster-types/test-type", 1)
		_, _ = fmt.Fprint(w, preflightLayoutReply(path, pools, 4))
	}))
	t.Cleanup(server.Close)
	return []string{envVar("ENDPOINT") + "=" + server.URL}
}
