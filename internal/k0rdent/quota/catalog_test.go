package quota_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
)

func TestQuotaReadsPreserveScopeOrderAndOptionalCounts(t *testing.T) {
	client := quotaReply(t, `{"dimensions":[{"dimension":"nodes","unit":"count","enforced":true,"overLimit":false,
		"headroom":0,"bindingScope":"project","scopes":[
			{"scope":"tenant","targetId":"org","used":4294967297,"overLimit":false},
			{"scope":"project","targetId":"team","limit":0,"used":0,"headroom":0,"overLimit":false}
		]}]}`)
	view, err := client.GetProjectQuota(t.Context(), "org", "team")
	if err != nil || len(view.Dimensions) != 1 || quota.ProfileDisplayName(view) != nil {
		t.Fatalf("project quota returned %+v, %v", view, err)
	}
	dimension := view.Dimensions[0]
	if dimension.Headroom == nil || *dimension.Headroom != 0 || len(dimension.Scopes) != 2 {
		t.Fatalf("dimension returned %+v", dimension)
	}
	org, project := dimension.Scopes[0], dimension.Scopes[1]
	if org.Scope != "tenant" || org.Used == nil || *org.Used != 4294967297 || org.Limit != nil || org.Headroom != nil {
		t.Fatalf("organization quota returned %+v", org)
	}
	if project.Scope != "project" || project.Limit == nil || *project.Limit != 0 || project.Used == nil || *project.Used != 0 {
		t.Fatalf("project quota returned %+v", project)
	}

	client = quotaReply(t, `{"dimensions":[]}`)
	view, err = client.GetTenantQuota(t.Context(), "org")
	if err != nil || view.Dimensions == nil || len(view.Dimensions) != 0 {
		t.Fatalf("empty quota returned %+v, %v", view, err)
	}

	client = quotaReply(t, `{"dimensions":[],"profile":{"id":"standard","displayName":"Standard"}}`)
	view, err = client.GetTenantQuota(t.Context(), "org")
	if name := quota.ProfileDisplayName(view); err != nil || name == nil || *name != "Standard" {
		t.Fatalf("named quota profile returned %+v, %v", view, err)
	}
}

func TestQuotaReadsPreserveAnUnknownBindingScope(t *testing.T) {
	client := quotaReply(t, `{"dimensions":[{"dimension":"nodes","headroom":1,"bindingScope":"future",
		"scopes":[{"scope":"tenant","targetId":"org"},{"scope":"future","targetId":"target","headroom":1}]}]}`)
	view, err := client.GetTenantQuota(t.Context(), "org")
	if err != nil || len(view.Dimensions) != 1 {
		t.Fatalf("quota view returned %+v, %v", view, err)
	}
	dimension := view.Dimensions[0]
	if dimension.BindingScope == nil || *dimension.BindingScope != "future" || len(dimension.Scopes) != 2 || dimension.Scopes[1].Scope != "future" {
		t.Fatalf("quota dimension lost its binding scope: %+v", dimension)
	}
}

func TestQuotaReadsRefuseIncompleteViewsAndOtherTargets(t *testing.T) {
	const tenantScope = `{"scope":"tenant","targetId":"org"}`
	for _, tc := range []struct {
		name, body string
		project    bool
	}{
		{name: "missing dimensions", body: `{}`},
		{name: "null dimensions", body: `{"dimensions":null}`},
		{name: "missing scopes", body: `{"dimensions":[{"dimension":"nodes"}]}`},
		{name: "empty scopes", body: `{"dimensions":[{"dimension":"nodes","scopes":[]}]}`},
		{name: "repeated organization", body: `{"dimensions":[{"dimension":"nodes","scopes":[` + tenantScope + `,` + tenantScope + `]}]}`},
		{name: "project before organization", body: `{"dimensions":[{"dimension":"nodes","scopes":[{"scope":"project","targetId":"team"},` + tenantScope + `]}]}`, project: true},
		{name: "repeated project", body: `{"dimensions":[{"dimension":"nodes","scopes":[` + tenantScope + `,{"scope":"project","targetId":"team"},{"scope":"project","targetId":"team"}]}]}`, project: true},
		{name: "repeated dimension", body: `{"dimensions":[{"dimension":"nodes","scopes":[` + tenantScope + `]},{"dimension":"nodes","scopes":[` + tenantScope + `]}]}`},
		{name: "other organization", body: `{"dimensions":[{"dimension":"nodes","scopes":[{"scope":"tenant","targetId":"other"}]}]}`},
		{name: "unexpected project scope", body: `{"dimensions":[{"dimension":"nodes","scopes":[` + tenantScope + `,{"scope":"project","targetId":"team"}]}]}`},
		{name: "other project", body: `{"dimensions":[{"dimension":"nodes","scopes":[` + tenantScope + `,{"scope":"project","targetId":"other"}]}]}`, project: true},
		{name: "negative headroom", body: `{"dimensions":[{"dimension":"nodes","headroom":-1,"scopes":[` + tenantScope + `]}]}`},
		{name: "negative scope count", body: `{"dimensions":[{"dimension":"nodes","scopes":[{"scope":"tenant","targetId":"org","used":-1}]}]}`},
		{name: "absent binding scope", body: `{"dimensions":[{"dimension":"nodes","headroom":2,"bindingScope":"project","scopes":[` + tenantScope + `]}]}`, project: true},
		{name: "more capacity than a scope", body: `{"dimensions":[{"dimension":"nodes","headroom":26,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org","headroom":26},{"scope":"project","targetId":"team","headroom":2}]}]}`, project: true},
		{name: "wrong binding headroom", body: `{"dimensions":[{"dimension":"nodes","headroom":2,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org","headroom":3}]}]}`},
		{name: "wrong binding on a tie", body: `{"dimensions":[{"dimension":"nodes","headroom":2,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org","headroom":2},{"scope":"project","targetId":"team","headroom":2}]}]}`, project: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := quotaReply(t, tc.body)
			if tc.project {
				view, err := client.GetProjectQuota(t.Context(), "org", "team")
				assertQuotaError(t, view, err, "getProjectQuota")
				return
			}
			view, err := client.GetTenantQuota(t.Context(), "org")
			assertQuotaError(t, view, err, "getTenantQuota")
		})
	}
}

func quotaReply(t *testing.T, body string) quota.Catalog {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "quota-read")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return quota.Catalog{Wire: wire}
}

func assertQuotaError(t *testing.T, view k0rdent.TenantQuotaView, err error, operation string) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if view.Dimensions != nil || quota.ProfileDisplayName(view) != nil || !ok || failure.StatusCode != http.StatusOK || failure.Operation != operation || failure.RequestID != "quota-read" {
		t.Fatalf("%s returned %+v, %v", operation, view, err)
	}
}
