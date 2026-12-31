package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSuppliedScopeProjectMustBeReadableInTheRunRegion(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := suppliedScopeProjectServer(t, status)
			d := hardwareReleaseDriver{do: env{
				"K0RDENT_ENDPOINT": api.URL, "K0RDENT_PROJECT": "main", "K0RDENT_REGION": "east",
				"K0RDENT_CLIENT_ID": "test", "K0RDENT_CLIENT_SECRET": "test-secret", pipelineScopeProject: "other",
			}}
			err := d.prepareScopeProject(t.Context(), false)
			if status == http.StatusOK && err != nil || status != http.StatusOK &&
				(err == nil || !strings.Contains(err.Error(), pipelineScopeProject) || !strings.Contains(err.Error(), fmt.Sprint(status))) {
				t.Errorf("preflight for HTTP %d returned %v", status, err)
			}
		})
	}
}

func suppliedScopeProjectServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			fmt.Fprint(w, `{"access_token":"test-access","token_type":"Bearer","expires_in":300}`)
		case "GET /v1/regions/east/projects/other/compute/clusters", "GET /v1/regions/local/projects/existing-project/compute/clusters":
			if r.Header.Get("Authorization") != "Bearer test-access" || r.URL.Query().Get("limit") != "1" {
				t.Errorf("unexpected second-project read: %s", r.URL)
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"clusters":[]}`)
		default:
			t.Errorf("unexpected preflight request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return api
}
