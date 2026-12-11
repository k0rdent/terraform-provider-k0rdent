package provider

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Import takes `organization/project`, or a bare id whose organization is
// looked up. Anything else is refused before it reaches a URL.
func TestProjectImportIDForms(t *testing.T) {
	cases := []struct {
		raw     string
		org, id string
		ok      bool
	}{
		{"org-ml/cp-production", "org-ml", "cp-production", true},
		{"cp-production", "", "cp-production", true},
		{"proj-a1b2c3d4", "", "proj-a1b2c3d4", true},
		{"", "", "", false},
		{"/cp-production", "", "", false},
		{"org-ml/", "", "", false},
		{"us-texas-1/org-ml/cp-production", "", "", false},

		// Both halves become segments of the request URL. The generated client
		// escapes a slash and not a dot, and the request builder finishes with
		// RFC 3986 reference resolution, so `..` in either half collapses the
		// path onto a different route. An import id writes straight to state
		// without passing the schema validator, so this is the only place that
		// catches it.
		{"..", "", "", false},
		{"../cp-production", "", "", false},
		{"org-ml/..", "", "", false},
		{"./cp-production", "", "", false},
		{"org-ml/.", "", "", false},
		{"org-ml/cp production", "", "", false},
		{"org-ml/CP-Production", "", "", false},
		{"org-ml/cp?x=1", "", "", false},
		{"org-ml/cp#frag", "", "", false},
	}
	for _, c := range cases {
		org, id, ok := splitProjectImportID(c.raw)
		if ok != c.ok || org != c.org || id != c.id {
			t.Errorf("%q: got %q %q %v, want %q %q %v", c.raw, org, id, ok, c.org, c.id, c.ok)
		}
	}
}

// Every field on Project is a pointer, because the whole type is readOnly and
// the generated client accepts a nil silently. The organization is the one
// field this resource cannot function without, and it is also the one the
// caller definitely knows, because it was in the URL it just called.
func TestProjectStateKeepsTheOrganizationWhenTheResponseOmitsIt(t *testing.T) {
	prior := projectModel{OrganizationID: types.StringValue("org-ml")}

	out := projectStateFrom(k0rdent.Project{Id: ptr("cp-production")}, prior)
	if out.OrganizationID.ValueString() != "org-ml" {
		t.Errorf("organization %q, want it kept from the request", out.OrganizationID.ValueString())
	}
	if !out.Status.IsNull() {
		t.Errorf("status %v, want null when the platform reported none", out.Status)
	}

	// And it is overridden when the platform does say, because the platform is
	// the authority on where the project actually ended up.
	out = projectStateFrom(k0rdent.Project{
		Id:             ptr("cp-production"),
		OrganizationId: ptr("org-elsewhere"),
	}, prior)
	if out.OrganizationID.ValueString() != "org-elsewhere" {
		t.Errorf("organization %q, want the platform's answer", out.OrganizationID.ValueString())
	}
}

// suspended and disabled are steady states the platform can hold a project in,
// and state has to report the status the platform gives. Only active is seen
// in an acceptance run, so this is the one check that a status other than
// active reaches state as it is. No wait reads these: a create doesn't wait,
// and the delete wait is covered by the lifecycle tests.
func TestProjectListReadsOneRowResponsesPastFortyPages(t *testing.T) {
	const total = 41
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		if got := r.URL.Query().Get("limit"); got != "500" {
			t.Errorf("limit = %q, want 500", got)
		}
		offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
		if err != nil {
			t.Errorf("offset: %v", err)
		}
		rows := []any{}
		if offset < total {
			rows = append(rows, map[string]any{
				"id": fmt.Sprintf("p-%02d", offset), "organizationId": "org-ml",
			})
		}
		return map[string]any{"totalCount": total, "projects": rows}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags diag.Diagnostics
	rows, ok := listProjects(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		k0rdent.ListProjectsParams{}, &diags)
	if !ok || diags.HasError() || len(rows) != total {
		t.Fatalf("list returned %d rows, ok %v, diagnostics %v, want %d rows", len(rows), ok, diags, total)
	}
	if len(api.calls) != total {
		t.Errorf("%d calls, want one for each of %d rows", len(api.calls), total)
	}
}

func TestBareProjectLookupRefusesAnUnverifiedOrganization(t *testing.T) {
	api := &projectAPI{list: func(_ *http.Request) map[string]any {
		return map[string]any{"totalCount": 2, "projects": []any{
			map[string]any{"id": "cp-production", "organizationId": "org-ml"},
		}}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags diag.Diagnostics
	org, ok := findProjectOrganization(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		"cp-production", &diags)
	if ok || org != "" || !diags.HasError() {
		t.Fatalf("lookup returned organization %q, ok %v, diagnostics %v", org, ok, diags)
	}
	if text := diagText(diags); !strings.Contains(text, "organization/project") {
		t.Errorf("error does not give the explicit organization import form: %s", text)
	}
}

func TestProjectDestroyDropsStateWhenIDIsReusedAfterDelete(t *testing.T) {
	var c deleteUIDCase
	for _, candidate := range deleteUIDCases() {
		if candidate.suffix == projectResourceSuffix {
			c = candidate
		}
	}
	read := func(writes, _ int) deleteView {
		if writes == 0 {
			return deleteView{uid: heldDeleteUID, state: "active"}
		}
		return deleteView{uid: otherDeleteUID, state: "active"}
	}
	c.destroy(t, read, always(http.StatusAccepted)).checkLeftForAnother(t, 1)
}

func TestProjectStateReportsEverySteadyStatus(t *testing.T) {
	for _, status := range []k0rdent.ProjectStatus{
		k0rdent.ProjectStatusActive,
		k0rdent.ProjectStatusSuspended,
		k0rdent.ProjectStatusDisabled,
		k0rdent.ProjectStatusDeleting,
	} {
		out := projectStateFrom(k0rdent.Project{Id: ptr("p"), Status: &status}, projectModel{})
		if out.Status.ValueString() != string(status) {
			t.Errorf("status %q, want %q", out.Status.ValueString(), status)
		}
	}
}
