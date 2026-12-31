package acceptance

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepResumesAfterReviewedCreate(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const id = "acc-reviewed-create"
	const uid = "00000000-0000-4000-8000-000000000064"
	var present atomic.Bool
	var deletes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == sweepWireToken:
			_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":3600}`)
		case req.Method == http.MethodPost && req.URL.Path == clusterCollection:
			present.Store(true)
			w.WriteHeader(http.StatusBadGateway)
		case req.Method == http.MethodGet && req.URL.Path == clusterCollection+"/"+id:
			if !present.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, pipelineNotFound)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"uid":%q}`, id, uid)
		case req.Method == http.MethodDelete && req.URL.Path == clusterCollection+"/"+id:
			deletes.Add(1)
			present.Store(false)
			w.WriteHeader(http.StatusNoContent)
		case req.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, emptySweepLists)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	setSweepWireEnv(t, upstream.URL)
	binding := sweepFixtureBinding(startSweepList(t, upstream.URL))
	p := newPipelineDeletionFixture(t, upstream)
	p.api(t.Context(), http.MethodPost, clusterCollection, map[string]string{"id": id}, http.StatusBadGateway)
	if err := runSweepers(sweptRegion); err == nil || !strings.Contains(err.Error(), "no confirmed answer") || deletes.Load() != 0 {
		t.Fatalf("the sweep ignored the missing receipt or wrote without authority: %v, %d deletes", err, deletes.Load())
	}
	auditRecoveredCluster(t, p, clusterCollection+"/"+id, uid)

	pending, err := realapi.PendingSweepCreates(binding)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending receipts: %v, %v", pending, err)
	}
	key := slices.Sorted(maps.Keys(pending))[0]
	if err := realapi.RecordSweepCreateReview(binding, key, "audit 317 verifies removal of UID "+uid); err != nil {
		t.Fatal(err)
	}
	if err := runSweepers(sweptRegion); err != nil || deletes.Load() != 1 {
		t.Fatalf("the recovered run could not pass its sweep: %v, %d deletes", err, deletes.Load())
	}
}

func auditRecoveredCluster(t *testing.T, p *pipelineRun, path, uid string) {
	t.Helper()
	_, raw := p.api(t.Context(), http.MethodGet, path, nil, http.StatusOK)
	if !strings.Contains(string(raw), uid) {
		t.Fatalf("fake audit found %s, want UID %s", raw, uid)
	}
	p.api(t.Context(), http.MethodDelete, path, nil, http.StatusNoContent)
	p.api(t.Context(), http.MethodGet, path, nil, http.StatusNotFound)
}
