package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestKindScopeProjectPreflightUsesOrganizationCredential(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			var grant struct {
				ID     string `json:"client_id"`
				Secret string `json:"client_secret"`
			}
			if err := json.NewDecoder(r.Body).Decode(&grant); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if grant.Secret != grant.ID+"-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":300}`, grant.ID)
		case "GET /v1/regions/local/projects/other/compute/clusters":
			if r.Header.Get("Authorization") != "Bearer organization" {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"the project account cannot read the second project"}`)
				return
			}
			fmt.Fprint(w, `{"clusters":[]}`)
		default:
			t.Errorf("unexpected preflight request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	// runKindHere clears the shared-stack setting before preparing the project.
	d := hardwareReleaseDriver{do: env{
		"K0RDENT_ENDPOINT": api.URL, "K0RDENT_REGION": "local", "K0RDENT_PROJECT": "main",
		"K0RDENT_CLIENT_ID": "project", "K0RDENT_CLIENT_SECRET": "project-secret",
		"REAL_API_ORG_CLIENT_ID": "organization", "REAL_API_ORG_CLIENT_SECRET": "organization-secret",
		pipelineScopeProject: "other", "REAL_API_OTHER_PROJECT": "other",
	}}
	if err := d.prepareScopeProject(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if d.do["K0RDENT_CLIENT_ID"] != "project" || d.do["K0RDENT_CLIENT_SECRET"] != "project-secret" {
		t.Fatal("preflight replaced the project account for the rest of the kind run")
	}
}
