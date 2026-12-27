package realapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestScopePermissionCheckMatchesKindContract(t *testing.T) {
	t.Parallel()
	// Recorded from the local v1.3.2 kind gateway with the three fixture checks.
	data, err := os.ReadFile("testdata/scope-permission-kind-v1.3.2.json")
	if err != nil {
		t.Fatal(err)
	}
	var exchange struct {
		Method, Path string
		Response     json.RawMessage
	}
	if err := json.Unmarshal(data, &exchange); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != exchange.Method || r.URL.Path != exchange.Path {
			t.Errorf("permission self-check sent %s %s, kind recorded %s %s", r.Method, r.URL.Path, exchange.Method, exchange.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(exchange.Response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	if err := checkScopeProjectPermissions(t.Context(), server.URL, "test-token", "kind"); err != nil {
		t.Fatal(err)
	}
}
