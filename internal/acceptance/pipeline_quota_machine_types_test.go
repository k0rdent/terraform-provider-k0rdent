package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

//nolint:paralleltest // The wait uses the acceptance environment.
func TestQuotaWaitNeedsEachMachineType(t *testing.T) {
	var gpuReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
		case strings.HasSuffix(r.URL.Path, "/quota"):
			_, _ = fmt.Fprintf(w, `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":2,"bindingScope":"project",
				"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":%q,"limit":3,"used":1,"headroom":2}]}]}`, accProject)
		case r.URL.Path == clusterTypeRef:
			_, _ = fmt.Fprint(w, `{"nodePools":[{"id":"control-plane","machineType":"/compute/machine-types/cpu","nodeCountDefault":1},
				{"id":"gpu-workers","machineType":"/compute/machine-types/gpu","nodeCountDefault":0}]}`)
		case r.URL.Path == "/api/v1/query":
			writeQuotaMachineCount(t, w, r, &gpuReads)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	setCleanupLandscape(t, true, server.URL, "fixture")
	for key, value := range map[string]string{
		poolcapacity.SourceSetting: "", quotaOrganization: "org-a", "REAL_API_NODE_BUDGET": "",
		"REAL_API_CAPACITY_POOLS": "nico/cpu=2 nico/gpu=1 nico/other=4",
		"REAL_API_PROMETHEUS_URL": server.URL + "/api/v1/query", "REAL_API_PROMETHEUS_TOKEN": "",
		realConfirm: "fixture", "ACC_REAL_PIPELINE_NODE_POOL": `{"gpu-workers":{"node_count":1}}`,
		provider.EnvVar("CLIENT_ID"): "fixture-client", provider.EnvVar("CLIENT_SECRET"): "fixture-quota-secret",
	} {
		t.Setenv(key, value)
	}
	was := quotaRoomWaits
	t.Cleanup(func() { quotaRoomWaits = was })
	quotaRoomWaits = quotaWaits{room: 3 * time.Second, outage: 3 * time.Second, pause: 10 * time.Millisecond}
	awaitCreateRoom(t, 2)
	if got := gpuReads.Load(); got != 2 {
		t.Errorf("the wait ended after %d GPU capacity readings, want 2 because the first had no free GPUs", got)
	}
}

func writeQuotaMachineCount(t *testing.T, w http.ResponseWriter, r *http.Request, gpuReads *atomic.Int32) {
	t.Helper()
	query := r.URL.Query()
	selector, now := query.Get("query"), query.Get("time")
	_, after, _ := strings.Cut(selector, `machine_type="`)
	machine, _, _ := strings.Cut(after, `"`)
	value := "2"
	switch {
	case strings.HasPrefix(selector, "timestamp("):
		value = now
	case machine == "gpu" && gpuReads.Add(1) == 1:
		value = "0"
	case machine == "gpu":
		value = "1"
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"kind":"free","provider":"nico","region":%q,"machine_type":%q},"value":[%s,%q]}]}}`, accRegion, machine, now, value)
}
