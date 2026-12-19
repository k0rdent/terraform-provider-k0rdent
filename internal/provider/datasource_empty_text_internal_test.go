package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestAReducedOrganizationRowReadsNoDescription(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/global/organizations" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"totalCount": 3, "organizations": []any{
			map[string]any{"id": "reduced", "displayName": "Kind Org", "status": "active",
				"selfLink": "/v1/regions/global/organizations/reduced", "description": "", "labels": map[string]any{}},
			map[string]any{"id": "full", "displayName": "Kind Org", "status": "active",
				"selfLink": "/v1/regions/global/organizations/full", "memberCount": 1, "labels": map[string]any{},
				"description": "Operator org for the kind real-auth (mock IdP) path"},
			map[string]any{"id": "legacy", "displayName": "", "status": "active",
				"selfLink": "/v1/regions/global/organizations/legacy", "memberCount": 1, "labels": map[string]any{},
				"description": ""},
		}})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &organizationsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got organizationsModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if resp.Diagnostics.HasError() || len(got.Organizations) != 3 {
		t.Fatalf("state: %v, %d rows", resp.Diagnostics.Errors(), len(got.Organizations))
	}
	full, legacy, reduced := got.Organizations[0], got.Organizations[1], got.Organizations[2]
	if !reduced.Description.IsNull() {
		t.Errorf("the reduced row's description reads %s, want null", reduced.Description)
	}
	if reduced.DisplayName.ValueString() != "Kind Org" || reduced.Status.ValueString() != "active" {
		t.Errorf("the reduced row's identity reads as %+v", reduced)
	}
	if full.Description.ValueString() != "Operator org for the kind real-auth (mock IdP) path" {
		t.Errorf("the full row's description reads %s", full.Description)
	}
	if !legacy.DisplayName.IsNull() || !legacy.Description.IsNull() {
		t.Errorf("an organization with no name or description reads %s and %s, want null for both",
			legacy.DisplayName, legacy.Description)
	}
}

func TestAnOrganizationWithNoDescriptionReadsNull(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"id": "o", "displayName": "", "status": "active", "description": "", "labels": map[string]any{},
		})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &organizationDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{"id": str("o")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got organizationDataSourceModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if !got.Description.IsNull() {
		t.Errorf("the description reads %s, want null", got.Description)
	}
	if !got.DisplayName.IsNull() {
		t.Errorf("the display name reads %s, want null", got.DisplayName)
	}
}

func projectRows(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/global/projects" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"totalCount": 2, "projects": []any{
			map[string]any{"id": "bare", "organizationId": "o", "region": "r", "status": "active",
				"displayName": "", "description": ""},
			map[string]any{"id": "named", "organizationId": "o", "region": "r", "status": "active",
				"displayName": "Named", "description": "Default project for the kind real-auth e2e path"},
		}})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestAProjectWithNoNameOrDescriptionReadsNullInTheList(t *testing.T) {
	resp := readTestDataSource(t, &projectsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, projectRows(t).URL, time.Minute)}}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got projectsModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if resp.Diagnostics.HasError() || len(got.Projects) != 2 {
		t.Fatalf("state: %v, %d rows", resp.Diagnostics.Errors(), len(got.Projects))
	}
	bare, named := got.Projects[0], got.Projects[1]
	if !bare.DisplayName.IsNull() || !bare.Description.IsNull() {
		t.Errorf("a project with no name or description reads %s and %s, want null for both",
			bare.DisplayName, bare.Description)
	}
	if named.DisplayName.ValueString() != "Named" ||
		named.Description.ValueString() != "Default project for the kind real-auth e2e path" {
		t.Errorf("a named project reads %s and %s", named.DisplayName, named.Description)
	}
}

func TestProjectIDsFollowTheSortedProjectRows(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{"totalCount": 4, "projects": []map[string]string{
			{"id": "z", "organizationId": "north"},
			{"id": "a", "organizationId": "south"},
			{"organizationId": "legacy"},
			{"id": "a", "organizationId": "north"},
		}})
	}))
	defer server.Close()
	resp := readTestDataSource(t, &projectsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}, nil)
	var got projectsModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if resp.Diagnostics.HasError() || len(got.Projects) != 4 {
		t.Fatalf("read: %v, %d project rows, want 4", resp.Diagnostics.Errors(), len(got.Projects))
	}
	if got.Projects[1].OrganizationID.ValueString() != "north" || got.Projects[2].OrganizationID.ValueString() != "south" {
		t.Errorf("project rows with the same ID are out of organization order: %v", got.Projects)
	}
	if !slices.Equal(got.IDs, []string{"a", "a", "z"}) {
		t.Errorf("project IDs = %v, want [a a z]", got.IDs)
	}
}

func TestAProjectWithNoNameOrDescriptionReadsNull(t *testing.T) {
	resp := readTestDataSource(t, &projectDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, projectRows(t).URL, time.Minute)}},
		map[string]tftypes.Value{"id": str("bare")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got projectDataSourceModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if !got.DisplayName.IsNull() || !got.Description.IsNull() {
		t.Errorf("the project reads %s and %s, want null for both", got.DisplayName, got.Description)
	}
}

func TestClusterKubeconfigDescribesNonemptyListBehavior(t *testing.T) {
	t.Run("schema limits the wait to an empty list", func(t *testing.T) {
		var resp datasource.SchemaResponse
		(&clusterKubeconfigDataSource{}).Schema(context.Background(), datasource.SchemaRequest{}, &resp)
		text := resp.Schema.MarkdownDescription
		for _, want := range []string{"empty kubeconfig list", "nonempty list", "first record with a warning",
			"If the list is empty and the cluster is still creating, updating, or `failed`, the data source fails at once."} {
			if !strings.Contains(text, want) {
				t.Errorf("schema description does not name %q:\n%s", want, text)
			}
		}
	})

	t.Run("a failed record ends the wait and is returned with a warning", func(t *testing.T) {
		platform := &kubeconfigPlatform{clusterState: "active", issueFailed: true}
		meta := platform.meta(t, time.Minute)
		items, diags := listKubeconfigs(context.Background(), meta, clusterTarget{region: "test", project: "test"}, "c1")
		if diags.HasError() {
			t.Fatalf("list kubeconfigs: %s", detailOf(diags))
		}
		if got := platform.listReads.Load(); got != 1 {
			t.Errorf("list calls = %d, want one", got)
		}
		chosen, pickDiags := pickKubeconfig(items, types.StringNull(), "c1")
		if chosen.Status == nil || string(*chosen.Status) != "failed" {
			t.Errorf("selected status = %v, want failed", chosen.Status)
		}
		warnings := pickDiags.Warnings()
		if len(warnings) != 1 || !strings.Contains(warnings[0].Detail(), "Reporting the first") {
			t.Errorf("warnings = %v, want the first-record warning", warnings)
		}
	})
}
