package realapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestHardwareCatalogProofChecksPlatformVersionsAndOutput(t *testing.T) {
	const version = "22222222-2222-2222-2222-222222222222"
	for _, tc := range []struct {
		name, output, detail string
	}{
		{"matching", "version 2, Kubernetes v1.35.5", "2"},
		{"wrong version in output", "version 3, Kubernetes v1.35.5", "2"},
		{"wrong Kubernetes version", "version 2, Kubernetes v1.35.4", "2"},
		{"missing version", "", "2"},
		{"list and detail disagree", "version 2, Kubernetes v1.35.5", "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/token"):
					fmt.Fprint(w, `{"access_token":"stand-in-token","expires_in":3600,"token_type":"Bearer"}`)
				case r.URL.Path == typePath("test-type")+"/versions" && r.URL.Query().Get("status") == "available":
					fmt.Fprintf(w, `{"versions":[{"versionId":%q,"status":"available","version":2}]}`, version)
				case r.URL.Path == typePath("test-type")+"/versions/"+version:
					fmt.Fprintf(w, `{"versionId":%q,"status":"available","version":%s,"k8s":{"k0sVersion":"v1.35.5"}}`, version, tc.detail)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			api, err := client(s.URL, k0rdent.NewServiceAccountCredential("id", "secret", nil))
			if err != nil {
				t.Fatal(err)
			}
			versions := attrs{}
			if tc.output != "" {
				versions[version] = tc.output
			}
			w := walkthroughRun{pick: walkthrough.Picks{Region: "local"}}
			raw := restJSON(t, attrs{
				"variables": attrs{"cluster_type": attrs{"value": "test-type"}, "cluster_type_version": attrs{"value": version}},
				"output_changes": attrs{"cluster_type": attrs{"after": attrs{
					"id": "test-type", "in_use": "version " + version + ", pinned", "versions": versions,
				}}},
			})
			plan, err := readSavedPlan([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			said, err := w.proveCatalog(t.Context(), api, plan)
			t.Logf("catalog proof: %s, %v", said, err)
			if (err == nil) != (tc.name == "matching") {
				t.Fatalf("unexpected verdict: %q, %v", said, err)
			}
		})
	}
}
