package project_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
)

func TestProjectReadsAndWritesCheckTheReportedScope(t *testing.T) {
	const link = "/v1/regions/global/organizations/org/projects/wanted"
	for _, tc := range []struct {
		name, method, operation, body string
		status                        int
		valid, serverAssigned         bool
		identityMismatch, keepsAnswer bool
	}{
		{"malformed read", http.MethodGet, "getProjectInOrg", `{"id":`, http.StatusOK, false, false, false, false},
		{"malformed update", http.MethodPatch, "updateProjectInOrg", `{"id":`, http.StatusOK, false, false, false, false},
		{"malformed create", http.MethodPost, "createProjectInOrg", `{"id":`, http.StatusCreated, false, false, false, true},
		{"different project", http.MethodGet, "getProjectInOrg", `{"id":"other","organizationId":"org"}`, http.StatusOK, false, false, true, false},
		{"different organization", http.MethodPatch, "updateProjectInOrg", `{"id":"wanted","organizationId":"other"}`, http.StatusOK, false, false, true, false},
		{"different link scope", http.MethodPost, "createProjectInOrg",
			`{"id":"wanted","selfLink":"/v1/regions/global/organizations/other/projects/wanted"}`, http.StatusCreated, false, false, true, false},
		{"server-assigned project disagrees with link", http.MethodPost, "createProjectInOrg",
			`{"id":"wanted","selfLink":"/v1/regions/global/organizations/org/projects/other"}`, http.StatusCreated, false, true, true, false},
		{"created project", http.MethodPost, "createProjectInOrg", `{"id":"wanted","selfLink":"` + link + `"}`, http.StatusCreated, true, true, false, false},
		{"unexpected create status", http.MethodPost, "createProjectInOrg", `{"id":"wanted","selfLink":"` + link + `"}`, http.StatusOK, false, true, false, true},
		{"matching link", http.MethodGet, "getProjectInOrg", `{"id":"wanted","selfLink":"` + link + `"}`, http.StatusOK, true, false, false, false},
		{"older reply", http.MethodPatch, "updateProjectInOrg", `{"id":"wanted","displayName":"Renamed"}`, http.StatusOK, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.Method != tc.method {
					t.Errorf("method = %q, want %q", req.Method, tc.method)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", "project-scope")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			client := project.FromClient(wire, behavior.RetryPolicy{})

			var receipt project.Receipt
			switch tc.method {
			case http.MethodGet:
				receipt, err = client.GetProjectInOrg(t.Context(), "org", "wanted")
			case http.MethodPatch:
				receipt, err = client.UpdateProjectInOrg(t.Context(), "org", "wanted", k0rdent.ProjectUpdateRequest{})
			case http.MethodPost:
				body := k0rdent.ProjectCreateRequest{Region: "region"}
				if !tc.serverAssigned {
					body.Id = new("wanted")
				}
				receipt, err = client.CreateProjectInOrg(t.Context(), "org", body)
			}
			if calls := calls.Load(); calls != 1 {
				t.Fatalf("requests = %d, want 1", calls)
			}
			got := receipt.Project
			if tc.valid {
				if err != nil || receipt.IdentityMismatch || receipt.Answer.HTTP == nil || got.Id == nil || *got.Id != "wanted" {
					t.Fatalf("project = %+v, error = %v", got, err)
				}
				return
			}
			var failure *k0rdent.APIError
			if !errors.As(err, &failure) || failure.StatusCode != tc.status || failure.Operation != tc.operation ||
				failure.RequestID != "project-scope" || receipt.IdentityMismatch != tc.identityMismatch ||
				(receipt.Answer.HTTP != nil) != tc.keepsAnswer || got.Id != nil || got.OrganizationId != nil || got.SelfLink != nil {
				t.Fatalf("project = %+v, error = %v", got, err)
			}
		})
	}
}

func TestProjectCreateKeepsMetadataForInterruptedSuccess(t *testing.T) {
	var calls atomic.Int32
	wire, err := k0rdent.NewClient("https://example.test", k0rdent.WithHTTPClient(&http.Client{
		Transport: projectRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"interrupted-create"}},
				Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"id":`),
					iotest.ErrReader(io.ErrUnexpectedEOF))),
			}, nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	client := project.FromClient(wire, behavior.RetryPolicy{})
	receipt, err := client.CreateProjectInOrg(t.Context(), "org", k0rdent.ProjectCreateRequest{Id: new("wanted"), Region: "region"})
	if calls.Load() != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || receipt.Answer.HTTP == nil ||
		receipt.Answer.HTTP.StatusCode != http.StatusCreated || k0rdent.RequestIDFromHeader(receipt.Answer.HTTP.Header) != "interrupted-create" {
		t.Fatalf("interrupted create made %d requests, receipt = %+v, error = %v", calls.Load(), receipt, err)
	}
}

type projectRoundTripFunc func(*http.Request) (*http.Response, error)

func (f projectRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
