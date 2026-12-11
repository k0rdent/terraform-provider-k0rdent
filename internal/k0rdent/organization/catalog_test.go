package organization_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/organization"
)

func TestOrganizationReadsCheckReportedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		refused    bool
	}{
		{name: "named detail", body: `{"id":"demo","selfLink":"https://example.test/prefix/v1/regions/global/organizations/demo"}`},
		{name: "legacy detail", body: `{"displayName":"Demo"}`},
		{name: "different ID", body: `{"id":"other"}`, refused: true},
		{name: "different link", body: `{"id":"demo","selfLink":"/v1/regions/global/organizations/other"}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := organizationReply(t, tc.body)
			row, err := client.GetOrganization(t.Context(), "demo")
			if tc.refused {
				assertOrganizationError(t, err, "getOrganization")
				if row.Id != nil || row.SelfLink != nil {
					t.Fatalf("read returned %+v", row)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOrganizationListKeepsReducedRowsAndRefusesConflictingLinks(t *testing.T) {
	const reduced = `{"id":"demo","status":"active","selfLink":"/v1/regions/global/organizations/demo"}`
	client := organizationReply(t, `{"organizations":[`+reduced+`]}`)
	page, err := client.ListOrganizations(t.Context(), nil)
	if err != nil || page.Organizations == nil || len(*page.Organizations) != 1 {
		t.Fatalf("reduced page returned %+v and %v", page, err)
	}
	row := (*page.Organizations)[0]
	if row.Id == nil || *row.Id != "demo" || row.Description != nil || row.MemberCount != nil {
		t.Fatalf("reduced identity returned %+v", row)
	}
	const conflicting = `{"id":"mismatched","selfLink":"/v1/regions/global/organizations/other"}`
	client = organizationReply(t, `{"organizations":[`+reduced+`,`+conflicting+`],"nextPageToken":"more"}`)
	page, err = client.ListOrganizations(t.Context(), nil)
	assertOrganizationError(t, err, "listOrganizations")
	if page.Organizations != nil || page.NextPageToken != nil {
		t.Fatalf("list returned parts of a rejected page: %+v", page)
	}
}

func organizationReply(t *testing.T, body string) organization.Catalog {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "org-catalog")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return organization.Catalog{Wire: wire}
}

func assertOrganizationError(t *testing.T, err error, operation string) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusOK || failure.Operation != operation || failure.RequestID != "org-catalog" {
		t.Fatalf("%s returned %v", operation, err)
	}
}
