package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// storeAnswer is one scripted reply. A nil body sends none.
type storeAnswer struct {
	status int
	body   map[string]any
}

func errorAnswer(status int, reason string) storeAnswer {
	return storeAnswer{status, map[string]any{"error": map[string]any{
		"code": status, "message": "refused", "details": []any{map[string]any{"reason": reason}},
	}}}
}

// scriptedStore answers a destroy's requests in order, whatever they are, and
// with the service's 404 once the script runs out. calls is the method of
// every request so far, in order.
func scriptedStore(t *testing.T, script ...storeAnswer) (url string, calls func() string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		answer := errorAnswer(http.StatusNotFound, "")
		if len(methods) < len(script) {
			answer = script[len(methods)]
		}
		methods = append(methods, r.Method)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		if answer.body == nil {
			return
		}
		if err := json.NewEncoder(w).Encode(answer.body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(methods, " ")
	}
}

// A DELETE refused as in use is followed by one read, and that read decides
// what happens next: a store that has gone ends the destroy there, an active
// one with nothing attached is sent the DELETE again, and anything else,
// a read that failed included, reports the refusal without sending again.
func TestFileStoreDeleteRefusedInUseFollowsTheRead(t *testing.T) {
	for name, tc := range map[string]struct {
		read    storeAnswer
		calls   string
		refused bool
	}{
		"gone":                    {errorAnswer(http.StatusNotFound, ""), "GET GET GET DELETE GET", false},
		"active, none attached":   {storeAnswer{http.StatusOK, heldStoreBody("active")}, "GET GET GET DELETE GET GET GET DELETE GET", false},
		"active, one attached":    {storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")}, "GET GET GET DELETE GET", true},
		"the read did not answer": {errorAnswer(http.StatusInternalServerError, ""), "GET GET GET DELETE GET", true},
	} {
		t.Run(name, func(t *testing.T) {
			active := storeAnswer{http.StatusOK, heldStoreBody("active")}
			url, calls := scriptedStore(t, active, active, active,
				errorAnswer(http.StatusConflict, "CONFLICT_IN_USE"),
				tc.read, active, active, storeAnswer{status: http.StatusNoContent})
			resp := deleteFileStore(t, url, map[string]tftypes.Value{"state": str("active")})
			if got := resp.Diagnostics.HasError(); got != tc.refused {
				t.Errorf("refusal reported = %v, want %v: %v", got, tc.refused, resp.Diagnostics)
			}
			if got := calls(); got != tc.calls {
				t.Errorf("requests = %s, want %s", got, tc.calls)
			}
		})
	}
}

// Absence after a detach ends the destroy without a DELETE.
func TestFileStoreDeleteGoesOnWhenTheStoreGoesMidDetach(t *testing.T) {
	url, calls := scriptedStore(t,
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, heldStoreBody("active")})
	resp := deleteFileStore(t, url, map[string]tftypes.Value{
		"state": str("active"), "consumers": consumersValue(t, &fileStoreResource{}, "10.0.0.31"),
	})
	if resp.Diagnostics.HasError() {
		t.Errorf("delete: %v", resp.Diagnostics.Errors())
	}
	if got, want := calls(), "GET GET GET PATCH GET GET"; got != want {
		t.Errorf("requests = %s, want %s", got, want)
	}
}

// State follows the store through the detach read by read, not only at the
// PATCH: a destroy that fails afterwards leaves the grants as the last read
// showed them.
func TestFileStoreDestroyRecordsEachReadOfTheDetach(t *testing.T) {
	revoking := heldStoreBody("active")
	revoking["reconciling"] = true
	revoking["consumerStatus"] = []any{map[string]any{"ref": "10.0.0.31", "state": "deleting"}}
	url, _ := scriptedStore(t,
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, withConsumers("active", "10.0.0.31")},
		storeAnswer{http.StatusOK, revoking},
		storeAnswer{http.StatusOK, heldStoreBody("active")},
		storeAnswer{http.StatusOK, heldStoreBody("active")},
		storeAnswer{http.StatusOK, heldStoreBody("active")},
		errorAnswer(http.StatusForbidden, ""))
	resp := deleteFileStore(t, url, map[string]tftypes.Value{
		"state": str("active"), "consumers": consumersValue(t, &fileStoreResource{}, "10.0.0.31"),
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("a refused delete reported success")
	}
	var m fileStoreModel
	if d := resp.State.Get(context.Background(), &m); d.HasError() {
		t.Fatal(d)
	}
	if got := m.ConsumerStatus.Elements(); len(got) != 0 {
		t.Errorf("state still holds the revocation the last read no longer showed: %v", got)
	}
}
