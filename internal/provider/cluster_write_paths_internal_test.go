package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A refused scale is sent again only while the held cluster reads `active`.
// A cluster under the id with another UID is not the held one, whatever its
// state, so the refusal is the answer.
func TestAScaleRefusedUnderAnotherUIDIsNotSentAgain(t *testing.T) {
	const held, other = "00000000-0000-4000-8000-000000000009", "00000000-0000-4000-8000-000000000123"
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, settlingScales: 1, settlingScaleBody: conflictV13(""),
		uidAt: func(int) string { return other }}
	r := &clusterResource{meta: testClusterMeta(t, api.serve(t).URL, time.Minute)}
	up, _ := poolChanges(map[string]int{"workers": 3}, map[string]int{"workers": 2})
	diags := r.scaleEach(context.Background(), heldTestCluster(r, held), up)
	if got := fmt.Sprint(api.calls); !diags.HasError() || got != "[scale 3]" {
		t.Errorf("calls = %s, want one refused scale; diagnostics:\n%s", got, diagText(diags))
	}
}

// A scale or a storage raise answered 2xx with no cluster in the body is
// reported as that, once, with nothing read or sent after it.
func TestAClusterWriteAnsweredWithoutAClusterSaysSo(t *testing.T) {
	for name, write := range map[string]func(*clusterResource) diag.Diagnostics{
		"scale": func(r *clusterResource) diag.Diagnostics {
			return r.scaleOnce(context.Background(), heldTestCluster(r, ""), k0rdent.ClusterScaleRequest{})
		},
		"storage raise": func(r *clusterResource) diag.Diagnostics {
			return r.raiseStorage(context.Background(), heldTestCluster(r, ""), types.Int64Value(250),
				func(context.Context) error { return nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			text := diagText(write(&clusterResource{meta: testClusterMeta(t, server.URL, time.Minute)}))
			if !strings.Contains(text, "answered 204 No Content with no cluster") || requests.Load() != 1 {
				t.Errorf("%d requests, diagnostics:\n%s", requests.Load(), text)
			}
		})
	}
}
