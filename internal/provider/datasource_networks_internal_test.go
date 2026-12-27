package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestNetworksDoNotPublishStateWhenTheSecondPageFails(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, detail string
		status       int
		body         map[string]any
	}{
		{
			name:   "unreadable union",
			detail: `network of type "unsupported"`,
			status: http.StatusOK,
			body: map[string]any{
				"totalCount": 2,
				"networks":   []any{map[string]any{"id": "b", "type": "unsupported", "displayName": "excluded"}},
			},
		},
		{
			name:   "page denied",
			detail: "late page denied",
			status: http.StatusForbidden,
			body:   map[string]any{"error": map[string]any{"code": 403, "message": "late page denied"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("offset") == "1" {
					writeTestJSON(t, w, tc.status, tc.body)
					return
				}
				writeTestJSON(t, w, http.StatusOK, map[string]any{
					"totalCount": 2,
					"networks":   []any{map[string]any{"id": "a", "type": "evpn", "displayName": "included"}},
				})
			}))
			t.Cleanup(server.Close)

			ds := &networksDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}
			resp := readTestDataSource(t, ds, map[string]tftypes.Value{"display_name_regex": str("^included$")})
			switch errs := resp.Diagnostics.Errors(); {
			case len(errs) != 1:
				t.Errorf("read errors = %v, want one error containing %q", errs, tc.detail)
			case !strings.Contains(errs[0].Detail(), tc.detail):
				t.Errorf("read error detail = %q, want it to contain %q", errs[0].Detail(), tc.detail)
			}
			var state networksModel
			if diags := resp.State.Get(context.Background(), &state); diags.HasError() {
				t.Fatalf("read state: %v", diags.Errors())
			}
			if state.Networks != nil || state.IDs != nil {
				t.Errorf("state published networks = %v and ids = %v after a failed read", state.Networks, state.IDs)
			}
		})
	}
}
