package provider

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A rate limited cancel is sent again only while the same cluster still runs
// the operation the action read.
func TestARateLimitedCancelIsResentOnlyForTheSameOperation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		uid, execution, state string
		cancels               int
	}{
		"unchanged":          {identityHeld, "op-1", "updating", 2},
		"another cluster":    {identityOther, "op-1", "updating", 1},
		"another operation":  {identityHeld, "op-2", "updating", 1},
		"operation finished": {identityHeld, "op-1", "active", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			uid, execution, state, status, cancels := identityHeld, "op-1", "updating", "running", 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if req.Method == http.MethodPost {
					if cancels++; cancels == 1 {
						uid, execution, state = tc.uid, tc.execution, tc.state
						w.Header().Set("Retry-After", "0")
						writeTestError(t, w, http.StatusTooManyRequests, "slow down")
						return
					}
					state, status = "active", "cancelled"
				}
				writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": uid, "state": state,
					"operation": map[string]any{"executionId": execution, "status": status}})
			}))
			t.Cleanup(server.Close)
			meta := testClusterMeta(t, server.URL, 20*time.Second)
			transport := newRateLimitTransport(testTransport(t))
			transport.backoffBase = time.Millisecond
			client, err := k0rdent.New(server.URL, k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			meta.Client = client
			act := &clusterCancelOperationAction{meta: meta}
			var resp action.InvokeResponse
			act.Invoke(t.Context(), action.InvokeRequest{Config: actionConfig(t, act, map[string]tftypes.Value{"cluster_id": str("c1")})}, &resp)
			mu.Lock()
			defer mu.Unlock()
			if cancels != tc.cancels || resp.Diagnostics.HasError() != (tc.cancels == 1) {
				t.Errorf("sent %d cancels, want %d: %s", cancels, tc.cancels, strings.TrimSpace(diagText(resp.Diagnostics)))
			}
		})
	}
}
