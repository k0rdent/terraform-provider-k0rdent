package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepReportsACommitMissingFromTheList(t *testing.T) {
	t.Setenv(realapi.HardwareSweepSnapshot, "")
	const requestID = "acc-hidden-create"
	var committed atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == sweepWireToken:
			_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":3600}`)
		case req.Method == http.MethodPost && req.URL.Path == clusterCollection:
			committed.Store(true)
			// The write landed, but the gateway lost the API's answer.
			w.WriteHeader(http.StatusGatewayTimeout)
		case req.Method == http.MethodGet:
			_, _ = fmt.Fprint(w, emptySweepLists)
		default:
			t.Errorf("unexpected write from sweep: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(upstream.Close)
	setSweepWireEnv(t, upstream.URL)
	startSweepList(t, upstream.URL)
	p := newPipelineDeletionFixture(t, upstream)
	p.api(t.Context(), http.MethodPost, clusterCollection, map[string]string{"id": requestID}, http.StatusGatewayTimeout)
	if !committed.Load() {
		t.Fatal("the create didn't commit on the fake")
	}
	if err := runSweepers(sweptRegion); err == nil || !strings.Contains(err.Error(), "no confirmed answer to POST "+clusterCollection) {
		t.Fatalf("the sweep returned %v after the listed inventory omitted a committed create", err)
	}
}
