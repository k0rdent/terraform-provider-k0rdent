package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestProjectUpdateKeepsPriorMetadataWhenUIDChangesAfterProof(t *testing.T) {
	var reads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
	})
	mux.HandleFunc("GET /v1/regions/global/organizations/org-ml/projects/cp-production", func(w http.ResponseWriter, _ *http.Request) {
		body := projectBody("active", "Production", "prior description")
		if reads.Add(1) == 2 {
			body["uid"] = otherUpdateUID
		}
		writeJSON(w, body)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	run := newProtocolRun(t, api.URL, projectResourceSuffix, map[string]tftypes.Value{
		"organization_id": str("org-ml"),
		"display_name":    str("Renamed"),
		"description":     str("planned description"),
	}, nil)
	prior := projectState(t, map[string]tftypes.Value{
		"display_name": str("Production"), "description": str("prior description"), "status": str("active"),
	})
	planned := projectState(t, map[string]tftypes.Value{
		"display_name": str("Renamed"), "description": str("planned description"), "status": str("active"),
	})
	// The first lookup proves the pending create. The second checks its UID before PATCH.
	private, err := json.Marshal(map[string][]byte{
		"unproven_create": []byte(`"org-ml/cp-production"`),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := run.apply(t.Context(), prior.Raw, protoPlan{state: planned.Raw, private: private})
	if n := reads.Load(); n != 2 {
		t.Fatalf("got %d project lookups, want 2", n)
	}
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !strings.Contains(errs[0], "The project changed identity before the update") {
		t.Fatalf("expected a UID mismatch, got %v", errs)
	}

	var attrs map[string]tftypes.Value
	if err := got.state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"display_name": "Production", "description": "prior description"} {
		if !attrs[key].Equal(str(want)) {
			t.Errorf("returned %s = %s, want prior value %q", key, attrs[key], want)
		}
	}
}
