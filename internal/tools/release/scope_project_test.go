package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

type permissionTarget struct {
	Action, Resource, ResourceType, ParentOrg string
}

func TestReleaseScopeProjectPreflightRefusesDeniedPermissions(t *testing.T) {
	t.Parallel()
	want := []permissionTarget{
		{Action: "org.projects.create", Resource: "test-org", ResourceType: "org"},
		{Action: "org.projects.delete", Resource: "test-org", ResourceType: "org"},
		{Action: "compute.resources.read", Resource: "acc-token-scope-permission-check", ResourceType: "project", ParentOrg: "test-org"},
	}
	for _, denied := range want {
		t.Run(denied.Action, func(t *testing.T) {
			t.Parallel()
			api := scopePreflightServer(t, want, denied.Action)
			driver := hardwareReleaseDriver{do: env{
				"K0RDENT_ENDPOINT": api.URL, "K0RDENT_PROJECT": "main-project", "REAL_API_ORGANIZATION_ID": "test-org",
				"K0RDENT_REGION": "local", "K0RDENT_CLIENT_ID": "test-client", "K0RDENT_CLIENT_SECRET": "test-secret",
			}}
			err := driver.prepareScopeProject(t.Context(), false)
			if err == nil || !strings.Contains(err.Error(), "missing permissions in organization test-org: "+denied.Action) ||
				!strings.Contains(err.Error(), "organizations-admin") || !strings.Contains(err.Error(), pipelineScopeProject) {
				t.Fatalf("want refusal naming %s and both remedies, got %v", denied.Action, err)
			}
		})
	}
}

func scopePreflightServer(t *testing.T, want []permissionTarget, denied string) *httptest.Server {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/regions/global/auth/token":
			fmt.Fprint(w, `{"access_token":"test-access","token_type":"Bearer","expires_in":300}`)
		case "/v1/regions/global/auth/check":
			var body struct {
				Token  string
				Checks []permissionTarget
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Token != "test-access" ||
				r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test-access" {
				http.Error(w, "invalid self-check", http.StatusBadRequest)
				return
			}
			if !slices.Equal(body.Checks, want) {
				t.Errorf("permission targets = %+v, want %+v", body.Checks, want)
			}
			results := make([]map[string]bool, 0, len(body.Checks))
			for _, check := range body.Checks {
				results = append(results, map[string]bool{"allowed": check.Action != denied})
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"results": results}); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected preflight request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return api
}

func TestReleaseScopeProjectKeepsSuppliedProject(t *testing.T) {
	t.Parallel()
	api := suppliedScopeProjectServer(t, http.StatusOK)
	for _, kind := range []bool{false, true} {
		driver := hardwareReleaseDriver{do: env{
			"K0RDENT_ENDPOINT": api.URL, "K0RDENT_REGION": "local",
			"K0RDENT_CLIENT_ID": "test", "K0RDENT_CLIENT_SECRET": "test-secret",
			"REAL_API_ORG_CLIENT_ID": "org", "REAL_API_ORG_CLIENT_SECRET": "org-secret",
			"K0RDENT_PROJECT": "main-project", pipelineScopeProject: "existing-project",
			"REAL_API_OTHER_PROJECT": "existing-inventory-exception",
		}}
		if err := driver.prepareScopeProject(t.Context(), kind); err != nil {
			t.Fatalf("supplied project must bypass provisioning preflight: %v", err)
		}
		err := driver.withScopeProject(t.Context(), releaseStep{}, tokenScopeCases, kind, func(child *hardwareReleaseDriver) error {
			if got := child.do[pipelineScopeProject]; got != "existing-project" {
				t.Errorf("scope test got project %q, want existing-project", got)
			}
			if got := child.do["REAL_API_OTHER_PROJECT"]; got != "existing-inventory-exception" {
				t.Errorf("inventory exception = %q, want existing-inventory-exception", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		driver.do[pipelineScopeProject] = "main-project"
		if err := driver.prepareScopeProject(t.Context(), kind); err == nil {
			t.Fatal("preflight accepted the main project as its own comparison project")
		}
	}
}

type testScopeProject string

func (p testScopeProject) Run(_ context.Context, _, _ string, _ io.Writer, use func(string) error) error {
	return use(string(p))
}

// Every test that looks for a cluster in the second project gets it.
func TestEveryScopeProjectCheckGetsTheTemporaryProject(t *testing.T) {
	t.Parallel()
	const id = "acc-run-token-scope"
	for _, test := range []string{testmatrix.PipelineNewClusterTest, testmatrix.PipelineSharedClusterTest, pipelineTokenScope + "/project"} {
		driver := hardwareReleaseDriver{do: env{}, scopeProject: testScopeProject(id)}
		err := driver.withScopeProject(t.Context(), releaseStep{CLI: hardwareTerraform}, requiredPipelineChecks(test, nil), false, func(child *hardwareReleaseDriver) error {
			if got := child.do[pipelineScopeProject]; got != id {
				t.Errorf("%s got project %q, want %q", test, got, id)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestReleaseScopeProjectAllowsTemporaryProjectInKindInventory(t *testing.T) {
	t.Parallel()
	const id = "acc-run-token-scope"
	driver := hardwareReleaseDriver{
		do:           env{"REAL_API_OTHER_PROJECT": "original-exception"},
		scopeProject: testScopeProject(id),
	}
	err := driver.withScopeProject(t.Context(), releaseStep{CLI: "terraform/1.15.5"}, tokenScopeCases, true, func(child *hardwareReleaseDriver) error {
		if got := child.do[pipelineScopeProject]; got != id {
			t.Errorf("scope case got project %q, want %q", got, id)
		}
		if got := child.do["REAL_API_OTHER_PROJECT"]; got != id {
			t.Errorf("kind inventory exception = %q, want %q", got, id)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := driver.do["REAL_API_OTHER_PROJECT"]; got != "original-exception" {
		t.Errorf("temporary inventory exception leaked into the parent stage: %q", got)
	}
}
