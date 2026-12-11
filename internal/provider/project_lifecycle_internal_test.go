package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// projectAPI answers the project operations from functions, and records what
// each request carried.
type projectAPI struct {
	mu      sync.Mutex
	calls   []string
	patched map[string]any
	reads   int
	get     func(reads int) (int, map[string]any)
	remove  func() (int, map[string]any)
	list    func(r *http.Request) map[string]any
	listed  int // rows the list has answered since the last offset 0
	// holds answers a list of what the project holds, by its last path
	// segment. Left nil, every one is empty.
	holds   func(collection string) (int, map[string]any)
	holdsIn func(region, collection string) (int, map[string]any)
	regions []map[string]any // nil answers listRegions with a 500
}

func withProjectHostingRegion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions" {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, map[string]any{"regions": []map[string]any{region("test", true)}})
	})
}

func (a *projectAPI) serve(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.calls = append(a.calls, r.Method+" "+r.URL.Path)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		reply := func(status int, body map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if body != nil {
				if err := json.NewEncoder(w).Encode(body); err != nil {
					t.Errorf("write: %v", err)
				}
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/regions":
			if a.regions == nil {
				reply(http.StatusInternalServerError, projectError(http.StatusInternalServerError, "UNAVAILABLE", "regions are unavailable"))
				return
			}
			reply(http.StatusOK, map[string]any{"regions": a.regions})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/regions/global/projects":
			body := a.list(r)
			a.checkPage(t, r, body)
			reply(http.StatusOK, body)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/regions/") &&
			strings.Contains(r.URL.Path, "/projects/") && !strings.Contains(r.URL.Path, "/organizations/"):
			region, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/regions/"), "/")
			collection := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if a.holdsIn != nil {
				reply(a.holdsIn(region, collection))
				return
			}
			if a.holds != nil {
				reply(a.holds(collection))
				return
			}
			reply(http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0})
		case r.Method == http.MethodGet:
			a.reads++
			reply(a.get(a.reads))
		case r.Method == http.MethodPatch:
			a.patched = map[string]any{}
			if err := json.Unmarshal(raw, &a.patched); err != nil {
				t.Errorf("PATCH body: %v", err)
			}
			reply(http.StatusOK, projectBody("active", "", ""))
		case r.Method == http.MethodDelete:
			reply(a.remove())
		}
	}))
}

// checkPage holds the project list to offset paging on the wire. The two
// styles are mutually exclusive, so a cursor parameter is a 422 upstream, and
// an offset that doesn't advance by the rows already read re-reads or skips a
// page.
func (a *projectAPI) checkPage(t *testing.T, r *http.Request, body map[string]any) {
	t.Helper()
	q := r.URL.Query()
	if q.Has("pageToken") || q.Has("pageSize") {
		t.Errorf("sent cursor paging on the project list: %s", r.URL.RawQuery)
	}
	if got := q.Get("limit"); got != strconv.Itoa(OffsetPageLimit) {
		t.Errorf("limit=%q, want %d", got, OffsetPageLimit)
	}
	if q.Get("offset") == "0" {
		a.listed = 0
	}
	if got := q.Get("offset"); got != strconv.Itoa(a.listed) {
		t.Errorf("offset=%q, want %d: the rows read so far", got, a.listed)
	}
	if rows, ok := body["projects"].([]any); ok {
		a.listed += len(rows)
	}
}

// projectBody is a Project as the platform writes it: displayName and
// description are always present, as "" when unset.
func projectBody(status, displayName, description string) map[string]any {
	return map[string]any{
		"id": "cp-production", "organizationId": "org-ml", "status": status,
		"displayName": displayName, "description": description,
		"selfLink": "/v1/regions/global/organizations/org-ml/projects/cp-production",
	}
}

func projectError(status int, reason, message string) map[string]any {
	return map[string]any{"error": map[string]any{
		"code": status, "reason": reason, "message": message, "requestId": "req-1",
	}}
}

func projectState(t *testing.T, set map[string]tftypes.Value) tfsdk.State {
	t.Helper()
	v := map[string]tftypes.Value{"id": str("cp-production"), "organization_id": str("org-ml")}
	for k, x := range set {
		v[k] = x
	}
	raw, s := testValue(t, &projectResource{}, v)
	return tfsdk.State{Raw: raw, Schema: s.Schema}
}

func deleteProject(t *testing.T, api *projectAPI) resource.DeleteResponse {
	t.Helper()
	return deleteProjectWith(t, api, false)
}

// deleteProjectWith runs the destroy with the provider block's
// delete_nonempty_projects set to allow.
func deleteProjectWith(t *testing.T, api *projectAPI, allow bool) resource.DeleteResponse {
	t.Helper()
	return deleteProjectTuned(t, api, func(meta *Meta) { meta.DeleteNonemptyProjects = allow })
}

// deleteProjectTuned runs the destroy with a test meta that tune changes
// first.
func deleteProjectTuned(t *testing.T, api *projectAPI, tune func(*Meta)) resource.DeleteResponse {
	t.Helper()
	return deleteProjectStateTuned(t, api, map[string]tftypes.Value{"region": str("test")}, tune)
}

func deleteRegionlessProjectTuned(t *testing.T, api *projectAPI, tune func(*Meta)) resource.DeleteResponse {
	t.Helper()
	return deleteProjectStateTuned(t, api, nil, tune)
}

func deleteProjectStateTuned(t *testing.T, api *projectAPI, values map[string]tftypes.Value, tune func(*Meta)) resource.DeleteResponse {
	t.Helper()
	server := api.serve(t)
	defer server.Close()
	state := projectState(t, values)
	resp := resource.DeleteResponse{State: state}
	r := &projectResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	tune(r.meta)
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
	return resp
}

// The platform returns both fields as "" when they were never set. A
// configuration that leaves them out must read that back as null, or the
// first apply fails as an inconsistent result.
func TestProjectStateReadsAnUnsetFieldAsNull(t *testing.T) {
	empty := ""
	got := projectStateFrom(k0rdent.Project{Id: ptr("p"), DisplayName: &empty, Description: &empty}, projectModel{
		DisplayName: types.StringNull(), Description: types.StringValue(""),
	})
	if !got.DisplayName.IsNull() {
		t.Errorf("display_name %v, want null for a field the configuration left out", got.DisplayName)
	}
	if got.Description.IsNull() || got.Description.ValueString() != "" {
		t.Errorf("description %v, want the empty string the configuration wrote", got.Description)
	}
}

// Removing a field from configuration has to clear it upstream. A PATCH that
// leaves the key out keeps the old value, and removing both would send `{}`,
// which the contract refuses.
func TestProjectUpdateClearsWhatConfigurationRemoved(t *testing.T) {
	api := &projectAPI{}
	server := api.serve(t)
	defer server.Close()

	state := projectState(t, map[string]tftypes.Value{
		"display_name": str("Production"), "description": str("the old one"), "status": str("active"),
	})
	plan := projectState(t, map[string]tftypes.Value{"status": str("active")})
	resp := resource.UpdateResponse{State: state}
	r := &projectResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	r.Update(context.Background(), resource.UpdateRequest{
		State: state, Plan: tfsdk.Plan(plan),
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics.Errors())
	}
	if api.patched["displayName"] != "" || api.patched["description"] != "" {
		t.Errorf("PATCH sent %v, want both fields cleared with an empty string", api.patched)
	}
	var out projectModel
	resp.State.Get(context.Background(), &out)
	if !out.DisplayName.IsNull() || !out.Description.IsNull() {
		t.Errorf("state %v %v, want both null as planned", out.DisplayName, out.Description)
	}
}

// A destroy that finds the project already being deleted, by an earlier
// destroy that timed out or by somebody else, has nothing to start. It waits
// out the teardown that is already running. A delete already running isn't
// checked, so lists that fail don't stop the wait.
func TestProjectDeleteResumesATeardownAlreadyRunning(t *testing.T) {
	api := &projectAPI{
		remove: func() (int, map[string]any) {
			return http.StatusConflict, projectError(http.StatusConflict, "CONFLICT",
				`conflict: project "cp-production" is already being deleted`)
		},
		get: func(reads int) (int, map[string]any) {
			if reads > 2 {
				return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "not found")
			}
			return http.StatusOK, projectBody("deleting", "", "")
		},
		holds: func(string) (int, map[string]any) {
			return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
		},
	}
	if resp := deleteProject(t, api); resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if api.reads < 3 {
		t.Errorf("%d reads, want the wait to run to the 404", api.reads)
	}
}

// The other 409 is a project that still holds clusters. That one is not
// waited on, and the platform's reason is what the operator needs to read.
func TestProjectDeleteReportsWhyItWasRefused(t *testing.T) {
	api := &projectAPI{
		remove: func() (int, map[string]any) {
			return http.StatusConflict, projectError(http.StatusConflict, "CONFLICT",
				`conflict: project "cp-production" still has 2 cluster(s); delete them before deleting the project`)
		},
		get: func(int) (int, map[string]any) { return http.StatusOK, projectBody("active", "", "") },
	}
	resp := deleteProject(t, api)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a refused delete reported success")
	}
	detail := resp.Diagnostics.Errors()[0].Detail()
	for _, want := range []string{"409", "still has 2 cluster(s)", "req-1"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail does not carry %q: %q", want, detail)
		}
	}
	if api.reads != 2 {
		t.Errorf("%d reads, want one before the delete, one to tell the two 409s apart and no wait", api.reads)
	}
}

// leftovers is a project holding a security group someone else made, one
// already being deleted, the platform's own default group of a VPC and a
// cluster's own network, with the file stores unreadable when unread is set.
func leftovers(unread bool) *projectAPI {
	return &projectAPI{
		remove: func() (int, map[string]any) { return http.StatusNoContent, nil },
		get: func(reads int) (int, map[string]any) {
			if reads > 1 {
				return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "not found")
			}
			return http.StatusOK, projectBody("active", "", "")
		},
		holds: func(collection string) (int, map[string]any) {
			switch collection {
			case "security-groups":
				return http.StatusOK, map[string]any{"securityGroups": []any{
					map[string]any{"id": "sg-left", "state": "active"},
					map[string]any{"id": "sg-going", "state": "deleting"},
					map[string]any{"id": "sg-vpc-default", "state": "active", "ownerKind": "vpc"},
				}, "totalCount": 3}
			case "file-stores":
				if unread {
					return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
				}
			}
			return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
		},
	}
}

const projectDeletePath = "DELETE /v1/regions/global/organizations/org-ml/projects/cp-production"

func regionlessProjectAPI() *projectAPI {
	return &projectAPI{
		regions: []map[string]any{region("east", true), region("west", true)},
		get: func(reads int) (int, map[string]any) {
			if reads > 1 {
				return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "not found")
			}
			return http.StatusOK, projectBody("active", "", "")
		},
		remove: func() (int, map[string]any) { return http.StatusNoContent, nil },
	}
}

func withoutProviderRegion(meta *Meta) { meta.Region = "" }

func regionlessProjectWithWesternGroup() *projectAPI {
	api := regionlessProjectAPI()
	api.holdsIn = func(region, collection string) (int, map[string]any) {
		if region == "west" && collection == "security-groups" {
			return http.StatusOK, map[string]any{"securityGroups": []any{
				map[string]any{"id": "sg-west", "state": "active"},
			}, "totalCount": 1}
		}
		return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
	}
	return api
}

func requireWesternGroupRefusal(t *testing.T, api *projectAPI, tune func(*Meta)) {
	t.Helper()
	resp := deleteRegionlessProjectTuned(t, api, tune)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a regionless project holding an object in its second region was deleted")
	}
	if errs := diagText(resp.Diagnostics.Errors()); !strings.Contains(errs, "security group `sg-west`") {
		t.Fatalf("the refusal doesn't name the second region's object:\n%s", errs)
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
}

func TestRegionlessProjectDeleteRefusesObjectInSecondRegion(t *testing.T) {
	requireWesternGroupRefusal(t, regionlessProjectWithWesternGroup(), withoutProviderRegion)
}

func TestRegionlessProjectDeleteIgnoresProviderRegion(t *testing.T) {
	requireWesternGroupRefusal(t, regionlessProjectWithWesternGroup(), func(meta *Meta) { meta.Region = "east" })
}

func TestRegionlessProjectDeleteAllowsEmptyProject(t *testing.T) {
	api := regionlessProjectAPI()
	resp := deleteRegionlessProjectTuned(t, api, withoutProviderRegion)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
}

func TestRegionlessProjectDeleteRefusesRegionMismatchWithRefreshAdvice(t *testing.T) {
	api := regionlessProjectAPI()
	api.holdsIn = func(region, collection string) (int, map[string]any) {
		if region == "west" && collection == "clusters" {
			return http.StatusConflict, projectError(http.StatusConflict, regionMismatch,
				`project "cp-production" is not in region "west"`)
		}
		return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
	}
	resp := deleteRegionlessProjectTuned(t, api, withoutProviderRegion)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project whose state has no region was deleted after a region mismatch")
	}
	errs := diagText(resp.Diagnostics.Errors())
	for _, want := range []string{regionMismatch, `project "cp-production" is not in region "west"`,
		"`terraform apply -refresh-only`", "destroy again"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the refusal doesn't say %q:\n%s", want, errs)
		}
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
}

func TestRegionlessProjectDeleteRefusesWithoutHostingRegions(t *testing.T) {
	api := regionlessProjectAPI()
	api.regions = []map[string]any{region("global", false)}
	resp := deleteRegionlessProjectTuned(t, api, withoutProviderRegion)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project with no hosting region to check was deleted")
	}
	errs := diagText(resp.Diagnostics.Errors())
	for _, want := range []string{"none of the listed regions can hold projects", "`delete_nonempty_projects = true`"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the refusal doesn't say %q:\n%s", want, errs)
		}
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
}

func TestRegionlessProjectDeleteKeepsRefusalWhenRegionListUnreadable(t *testing.T) {
	api := regionlessProjectAPI()
	api.regions = nil
	resp := deleteRegionlessProjectTuned(t, api, withoutProviderRegion)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project whose regions couldn't be listed was deleted")
	}
	errs := diagText(resp.Diagnostics.Errors())
	for _, want := range []string{"regions:", "regions are unavailable", "`delete_nonempty_projects = true`"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the refusal doesn't say %q:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, "the project has no region to list in") {
		t.Errorf("the refusal doesn't name the failed region list:\n%s", errs)
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
}

// A destroy refuses a project that still holds objects, and sends no
// DELETE. It names each one and its kind, says why they're most likely
// someone else's, and gives both ways on: remove them, or set the provider
// setting. A group already being deleted isn't named.
func TestProjectDeleteRefusesAProjectThatStillHoldsObjects(t *testing.T) {
	api := leftovers(false)
	resp := deleteProject(t, api)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project that still holds a security group was deleted")
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
	errs := diagText(resp.Diagnostics.Errors())
	for _, want := range []string{`Project "cp-production" still holds objects, so it wasn't deleted`,
		"security group `sg-left`", "made outside this configuration", "gets those objects back", "quota",
		"import it into a configuration and destroy it", "`delete_nonempty_projects = true`",
		"K0RDENT_DELETE_NONEMPTY_PROJECTS=true"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the error doesn't say %q:\n%s", want, errs)
		}
	}
	for _, unwanted := range []string{"sg-going", "sg-vpc-default"} {
		if strings.Contains(errs, unwanted) {
			t.Errorf("the error names %s, which the tenant can't or needn't delete:\n%s", unwanted, errs)
		}
	}
}

func TestProjectDeleteRefusesForPeerings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		peering    func() (int, map[string]any)
		wantDetail string
	}{
		{"active", func() (int, map[string]any) {
			return http.StatusOK, holdsBody("peerings", []any{map[string]any{"id": "edge-to-other", "state": "active"}})
		}, "VPC peering `edge-to-other`"},
		{"unreadable", func() (int, map[string]any) {
			return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
		}, "VPC peerings for edge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := leftovers(false)
			api.holds = func(collection string) (int, map[string]any) {
				switch collection {
				case "vpcs":
					return http.StatusOK, holdsBody("vpcs", []any{map[string]any{"id": "edge", "state": "active"}})
				case "peerings":
					return tc.peering()
				default:
					return http.StatusOK, holdsBody(collection, []any{})
				}
			}
			resp := deleteProject(t, api)
			checkPeeringDeleteRefusal(t, resp, api, tc.name, tc.wantDetail)
		})
	}
}

func TestProjectDeleteAfterVPCGone(t *testing.T) {
	for _, parentGone := range []bool{true, false} {
		t.Run(fmt.Sprintf("parent gone %t", parentGone), func(t *testing.T) {
			api := leftovers(false)
			api.holds = func(collection string) (int, map[string]any) {
				switch collection {
				case "vpcs":
					return http.StatusOK, holdsBody("vpcs", []any{map[string]any{"id": "edge", "state": "deleting"}})
				case "peerings":
					return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "VPC unavailable")
				case "edge":
					if parentGone {
						return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "VPC unavailable")
					}
					return http.StatusOK, map[string]any{"id": "edge", "state": "deleting"}
				default:
					return http.StatusOK, holdsBody(collection, []any{})
				}
			}
			resp := deleteProject(t, api)
			sent := slices.Contains(api.calls, projectDeletePath)
			if sent != parentGone || resp.Diagnostics.HasError() == parentGone {
				t.Fatalf("project DELETE sent = %t, diagnostics = %s", sent, diagText(resp.Diagnostics))
			}
		})
	}
}

func checkPeeringDeleteRefusal(t *testing.T, resp resource.DeleteResponse, api *projectAPI, name, wantDetail string) {
	t.Helper()
	if !resp.Diagnostics.HasError() {
		t.Errorf("deleted project with %s peering inventory", name)
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("sent project DELETE: %v", api.calls)
	}
	nested := "GET /v1/regions/test/projects/cp-production/networking/vpcs/edge/peerings"
	if !slices.Contains(api.calls, nested) {
		t.Errorf("did not read the nested peering list: %v", api.calls)
	}
	if !strings.Contains(diagText(resp.Diagnostics.Errors()), wantDetail) {
		t.Errorf("diagnostics do not contain %q: %v", wantDetail, resp.Diagnostics)
	}
}

func TestLegacyProjectDeleteNeedsARegionOrExplicitOverride(t *testing.T) {
	t.Run("no region", func(t *testing.T) {
		api := leftovers(false)
		resp := deleteProjectStateTuned(t, api, nil, func(meta *Meta) { meta.Region = "" })
		if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics.Errors()), "regions:") {
			t.Fatalf("delete without a region: %v", resp.Diagnostics)
		}
		if slices.Contains(api.calls, projectDeletePath) {
			t.Errorf("a DELETE was sent: %v", api.calls)
		}
	})
	t.Run("explicit override", func(t *testing.T) {
		api := leftovers(false)
		resp := deleteProjectStateTuned(t, api, nil, func(meta *Meta) {
			meta.Region = ""
			meta.DeleteNonemptyProjects = true
		})
		if resp.Diagnostics.HasError() {
			t.Fatalf("delete with the override: %v", resp.Diagnostics.Errors())
		}
		if !slices.Contains(api.calls, projectDeletePath) {
			t.Errorf("no DELETE was sent: %v", api.calls)
		}
	})
}

// A list that can't be read refuses the delete too, naming the list and the
// setting that skips the check. A project that wasn't checked isn't deleted.
func TestProjectDeleteRefusesAProjectItCouldntCheck(t *testing.T) {
	api := leftovers(true)
	api.holds = func(collection string) (int, map[string]any) {
		if collection == "file-stores" {
			return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
		}
		return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
	}
	resp := deleteProject(t, api)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project whose file stores couldn't be listed was deleted")
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
	errs := diagText(resp.Diagnostics.Errors())
	for _, want := range []string{`Couldn't check what project "cp-production" still holds, so it wasn't deleted`,
		"file stores: ", "`delete_nonempty_projects = true`"} {
		if !strings.Contains(errs, want) {
			t.Errorf("the error doesn't say %q:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, "still holds objects") {
		t.Errorf("a project holding nothing readable is said to hold objects:\n%s", errs)
	}
}

func TestProjectDeleteRefusesUnsettledList(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		if collection == "security-groups" {
			return http.StatusOK, map[string]any{"securityGroups": []any{}, "totalCount": 1}
		}
		return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
	}
	resp := deleteProject(t, api)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project whose security group list never settled was deleted")
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
	errs := diagText(resp.Diagnostics.Errors())
	if !strings.Contains(errs, "security groups: the list changed while it was read") {
		t.Errorf("the refusal doesn't name the unsettled list:\n%s", errs)
	}
}

// Only the platform's own objects left, which go with their owner and which
// the tenant API won't delete, don't refuse the delete. They're named.
func TestProjectDeleteCarriesOnPastThePlatformsOwnObjects(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		if collection == "security-groups" {
			return http.StatusOK, map[string]any{"securityGroups": []any{
				map[string]any{"id": "sg-vpc-default", "state": "active", "ownerKind": "vpc"},
			}, "totalCount": 1}
		}
		return http.StatusOK, map[string]any{collection: []any{}, "totalCount": 0}
	}
	resp := deleteProject(t, api)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); !strings.Contains(w, "security group `sg-vpc-default`") {
		t.Errorf("the warning doesn't name the default group:\n%s", w)
	}
}

const (
	clusterUID = "4f1c7a52-0000-4000-8000-000000000001"
	vpcUID     = "4f1c7a52-0000-4000-8000-000000000002"
)

// holdsBody is a list of what a project holds, by its last path segment,
// under the key the platform answers it with.
func holdsBody(collection string, rows []any) map[string]any {
	key := map[string]string{"instance-groups": "instanceGroups", "security-groups": "securityGroups",
		"file-stores": "fileStores"}[collection]
	if key == "" {
		key = collection
	}
	return map[string]any{key: rows, "totalCount": len(rows)}
}

// clusterVPC is what the cluster-create workflow makes for a cluster `train`:
// a VPC owned by its uid, the VPC's default group and the cluster's own
// network, whose clusterId carries the cluster's id as the fake's does.
func clusterVPC(collection string) []any {
	switch collection {
	case "vpcs":
		return []any{map[string]any{"id": "train-vpc", "uid": vpcUID, "state": "active",
			"ownerKind": "cluster", "ownerId": clusterUID}}
	case "security-groups":
		return []any{map[string]any{"id": "sg-train-vpc", "state": "active", "ownerKind": "vpc", "ownerId": vpcUID}}
	case "networks":
		return []any{map[string]any{"type": "evpn", "id": "train-net", "uid": "4f1c7a52-0000-4000-8000-000000000003",
			"state": "active", "clusterId": "train"}}
	}
	return []any{}
}

// A cluster deleted right after its create can leave its VPC behind, with the
// VPC's default group and nothing else. The tenant API has no VPC delete, so
// the destroy goes on, and the warning names the VPC alone, says the platform
// made it and says only the platform's operator can remove it. A VPC with no
// owner, uid or ownerKind is the platform's all the same.
func TestProjectDeleteCarriesOnPastAVPCWhoseClusterIsGone(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		switch collection {
		case "networks":
			rows = []any{}
		case "vpcs":
			rows = append(rows, map[string]any{"id": "bare-vpc", "state": "active"})
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	resp := deleteProject(t, api)
	if resp.Diagnostics.HasError() {
		t.Fatalf("a project holding only the platform's VPC wasn't deleted: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	w := diagText(resp.Diagnostics.Warnings())
	for _, want := range []string{`Project "cp-production" still holds objects the platform made`,
		"VPC `train-vpc`, made for a cluster", "VPC `bare-vpc`\n", "can't delete or import them", "platform's operator"} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning doesn't say %q:\n%s", want, w)
		}
	}
	for _, unwanted := range []string{"sg-train-vpc", "console or the CLI", "outside this configuration"} {
		if strings.Contains(w, unwanted) {
			t.Errorf("the warning says %q:\n%s", unwanted, w)
		}
	}
}

// A new project that gets an earlier project's VPC back names it as the
// platform's, not among what the tenant can import or delete.
func TestProjectCreateNamesAnInheritedVPCAsThePlatforms(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		if collection == "networks" {
			rows = []any{}
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	server := api.serve(t)
	t.Cleanup(server.Close)
	var diags diag.Diagnostics
	warnProjectInherits(context.Background(), testClusterMeta(t, server.URL, time.Minute), "test", "cp-production", "org-ml", &diags)
	w := diagText(diags.Warnings())
	for _, want := range []string{`Project "cp-production" still holds objects the platform made`,
		"VPC `train-vpc`, made for a cluster", "platform's operator"} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning doesn't say %q:\n%s", want, w)
		}
	}
	for _, unwanted := range []string{"sg-train-vpc", "Import the ones you want"} {
		if strings.Contains(w, unwanted) {
			t.Errorf("the warning says %q:\n%s", unwanted, w)
		}
	}
}

// The platform's objects whose owner is still listed, even while it's being
// deleted, go with it, so a destroy that reaches the project then says
// nothing about them.
func TestProjectDeleteSaysNothingOfObjectsThatGoWithTheirOwner(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		if collection == "clusters" {
			rows = []any{map[string]any{"id": "train", "uid": clusterUID, "state": "deleting"}}
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	resp := deleteProject(t, api)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if len(resp.Diagnostics.Warnings()) > 0 {
		t.Errorf("objects going with their cluster were warned about:\n%s", diagText(resp.Diagnostics.Warnings()))
	}
}

// A VPC whose cluster can't be listed isn't called a leftover: the cluster
// may be there. The unread list is what the destroy reports.
func TestProjectDeleteDoesntCallAVPCALeftoverWhenItsOwnersListFailed(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		if collection == "clusters" {
			return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
		}
		rows := clusterVPC(collection)
		return http.StatusOK, holdsBody(collection, rows)
	}
	resp := deleteProjectWith(t, api, true)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	w := diagText(resp.Diagnostics.Warnings())
	if !strings.Contains(w, "clusters: ") {
		t.Errorf("the warnings don't name the unread cluster list:\n%s", w)
	}
	for _, unwanted := range []string{"train-vpc", "train-net", "objects the platform made"} {
		if strings.Contains(w, unwanted) {
			t.Errorf("the warnings say %q:\n%s", unwanted, w)
		}
	}
}

// lists counts the lists of one collection the project holds that api
// answered.
func (a *projectAPI) lists(collection string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if strings.HasPrefix(c, "GET /v1/regions/test/projects/") && strings.HasSuffix(c, "/"+collection) {
			n++
		}
	}
	return n
}

// orphanedVPC is a project holding a cluster's VPC whose cluster is gone and
// the VPC's default group. The VPC is listed active for the first shown
// lists of VPCs, or for every one when shown is negative, and later answers
// what after does with the VPC's own row.
func orphanedVPC(shown int, after func(vpc map[string]any) (int, map[string]any)) *projectAPI {
	api := leftovers(false)
	vpcs := 0
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		switch collection {
		case "networks":
			rows = []any{}
		case "vpcs":
			if vpc, ok := rows[0].(map[string]any); ok && shown >= 0 && vpcs >= shown {
				return after(vpc)
			}
			vpcs++
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	return api
}

// vpcGone answers a list of VPCs without the VPC.
func vpcGone(map[string]any) (int, map[string]any) {
	return http.StatusOK, holdsBody("vpcs", []any{})
}

// leftoverWait sets the wait for the platform's leftovers to window, listing
// every interval.
func leftoverWait(window, interval time.Duration) func(*Meta) {
	return func(meta *Meta) {
		meta.Wait.LeftoverWindow, meta.Wait.Interval = window, interval
	}
}

// A cluster's VPC still listed for a while after the cluster went, as on
// hardware, is waited on and not warned about once it goes or turns
// `deleting`. Only the VPCs are listed again: the group goes with the VPC,
// so it isn't waited on.
func TestProjectDeleteWaitsForAVPCThePlatformIsStillRemoving(t *testing.T) {
	for name, after := range map[string]func(map[string]any) (int, map[string]any){
		"gone": vpcGone,
		"deleting": func(vpc map[string]any) (int, map[string]any) {
			vpc["state"] = "deleting"
			return http.StatusOK, holdsBody("vpcs", []any{vpc})
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := orphanedVPC(2, after)
			resp := deleteProjectTuned(t, api, leftoverWait(time.Minute, time.Millisecond))
			checkRemovedVPCProjectDelete(t, resp, api)
		})
	}
}

func checkRemovedVPCProjectDelete(t *testing.T, resp resource.DeleteResponse, api *projectAPI) {
	t.Helper()
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); w != "" {
		t.Errorf("a VPC the platform removed during the wait was warned about:\n%s", w)
	}
	if got := api.lists("vpcs"); got != 3 {
		t.Errorf("VPCs listed %d times, want 3: twice with the VPC, once without", got)
	}
	if got := api.lists("security-groups"); got != 1 {
		t.Errorf("security groups listed %d times, want 1: no leftover is a group", got)
	}
}

// A VPC list that fails during the wait doesn't count the VPC as gone, so the
// warning still names it.
func TestProjectDeleteStillWarnsWhenTheVPCsCantBeListedAgain(t *testing.T) {
	api := orphanedVPC(1, func(map[string]any) (int, map[string]any) {
		return http.StatusForbidden, projectError(http.StatusForbidden, "FORBIDDEN", "forbidden")
	})
	resp := deleteProjectTuned(t, api, leftoverWait(50*time.Millisecond, 10*time.Millisecond))
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); !strings.Contains(w, "VPC `train-vpc`") {
		t.Errorf("the warning doesn't name a VPC that couldn't be listed again:\n%s", w)
	}
}

func TestProjectDeleteStillWarnsWhenTheVPCListNeverSettles(t *testing.T) {
	api := orphanedVPC(1, func(map[string]any) (int, map[string]any) {
		return http.StatusOK, map[string]any{"vpcs": []any{}, "totalCount": 1}
	})
	resp := deleteProjectTuned(t, api, leftoverWait(50*time.Millisecond, 10*time.Millisecond))
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); !strings.Contains(w, "VPC `train-vpc`") {
		t.Errorf("the warning doesn't name a VPC whose list never settled:\n%s", w)
	}
}

// A VPC the platform never removes is warned about once the wait's window
// passes, and the project's DELETE is still sent.
func TestProjectDeleteWarnsAboutAVPCStillThereAfterTheWait(t *testing.T) {
	api := orphanedVPC(-1, vpcGone)
	window := 100 * time.Millisecond
	started := time.Now()
	resp := deleteProjectTuned(t, api, leftoverWait(window, 10*time.Millisecond))
	took := time.Since(started)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); !strings.Contains(w, "VPC `train-vpc`, made for a cluster") {
		t.Errorf("the warning doesn't name the VPC still there:\n%s", w)
	}
	if got := api.lists("vpcs"); got < 3 {
		t.Errorf("VPCs listed %d times: the destroy didn't wait for the platform", got)
	}
	if took < window || took > 10*window {
		t.Errorf("the destroy took %s with a window of %s", took, window)
	}
}

// The wait takes at most half of what's left of the destroy's deadline, so a
// short timeouts.delete still sends the DELETE, and warns.
func TestProjectDeleteWaitLeavesTheDestroyTimeToDelete(t *testing.T) {
	api := orphanedVPC(-1, vpcGone)
	timeout := 400 * time.Millisecond
	started := time.Now()
	resp := deleteProjectTuned(t, api, func(meta *Meta) {
		leftoverWait(time.Hour, 10*time.Millisecond)(meta)
		meta.Wait.Timeout = timeout
	})
	took := time.Since(started)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the wait took the destroy's deadline: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	if w := diagText(resp.Diagnostics.Warnings()); !strings.Contains(w, "VPC `train-vpc`") {
		t.Errorf("the warning doesn't name the VPC still there:\n%s", w)
	}
	if took >= timeout {
		t.Errorf("the destroy took %s against a deadline of %s", took, timeout)
	}
}

// A project holding none of the platform's leftovers lists each kind once
// and doesn't wait, so a clean destroy costs nothing more.
func TestProjectDeleteDoesntWaitWithNoLeftovers(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		if collection == "clusters" {
			rows = []any{map[string]any{"id": "train", "uid": clusterUID, "state": "deleting"}}
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	started := time.Now()
	resp := deleteProjectTuned(t, api, leftoverWait(time.Hour, time.Hour))
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("the destroy took %s with nothing to wait for", took)
	}
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	for _, c := range []string{"clusters", "instance-groups", "vpcs", "networks", "security-groups", "file-stores"} {
		if got := api.lists(c); got != 1 {
			t.Errorf("%s listed %d times, want 1", c, got)
		}
	}
}

// A project holding a tenant's object is refused at once, without waiting
// for the platform's leftovers beside it.
func TestProjectDeleteRefusesAHeldObjectWithoutWaiting(t *testing.T) {
	api := leftovers(false)
	api.holds = func(collection string) (int, map[string]any) {
		rows := clusterVPC(collection)
		switch collection {
		case "networks":
			rows = []any{}
		case "file-stores":
			rows = []any{map[string]any{"id": "fs-left", "state": "available"}}
		}
		return http.StatusOK, holdsBody(collection, rows)
	}
	resp := deleteProjectTuned(t, api, leftoverWait(time.Hour, 10*time.Millisecond))
	if !resp.Diagnostics.HasError() {
		t.Fatal("a project holding a file store was deleted")
	}
	if slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("a DELETE was sent: %v", api.calls)
	}
	if errs := diagText(resp.Diagnostics.Errors()); !strings.Contains(errs, "file store `fs-left`") {
		t.Errorf("the refusal doesn't name the file store:\n%s", errs)
	}
	if got := api.lists("vpcs"); got != 1 {
		t.Errorf("VPCs listed %d times, want 1: a refusal doesn't wait", got)
	}
}

// With delete_nonempty_projects set, the destroy names what the project
// still holds, which the platform keeps under its id, and a list it can't
// read says so. Neither stops the DELETE.
func TestProjectDeleteWithTheSettingNamesWhatItLeavesAndCarriesOn(t *testing.T) {
	api := leftovers(true)
	resp := deleteProjectWith(t, api, true)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics.Errors())
	}
	if !slices.Contains(api.calls, projectDeletePath) {
		t.Errorf("no DELETE was sent: %v", api.calls)
	}
	warnings := diagText(resp.Diagnostics.Warnings())
	for _, want := range []string{"security group `sg-left`", "security group `sg-vpc-default`",
		"gets those objects back", "quota", "Couldn't check what project", "file stores: "} {
		if !strings.Contains(warnings, want) {
			t.Errorf("the warnings don't say %q:\n%s", want, warnings)
		}
	}
	if strings.Contains(warnings, "sg-going") {
		t.Errorf("a group already being deleted is named as left:\n%s", warnings)
	}
}

// An empty status is not progress. Treating it as `deleting` would spend the
// whole timeout on a response the provider cannot read.
func TestProjectDeleteFailsOnAnEmptyStatus(t *testing.T) {
	api := &projectAPI{
		remove: func() (int, map[string]any) { return http.StatusNoContent, nil },
		get:    func(int) (int, map[string]any) { return http.StatusOK, projectBody("", "", "") },
	}
	resp := deleteProject(t, api)
	if !resp.Diagnostics.HasError() {
		t.Fatal("an empty status was waited on")
	}
	if d := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(d, `""`) {
		t.Errorf("the error does not name the empty status: %q", d)
	}
	// The read before the DELETE takes no view of the status. The wait's
	// first read is where it stops.
	if api.reads != 2 {
		t.Errorf("%d reads, want it to stop on the wait's first", api.reads)
	}
}

// A bare id is enough while one organization holds it. The list is searched
// rather than walked, and only an exact match counts: the search is a
// substring match.
func TestProjectOrganizationIsFoundFromABareID(t *testing.T) {
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		if got := r.URL.Query().Get("search"); got != "cp-production" {
			t.Errorf("search=%q, want the id", got)
		}
		return map[string]any{"totalCount": 2, "projects": []any{
			map[string]any{"id": "cp-production-old", "organizationId": "org-other"},
			map[string]any{"id": "cp-production", "organizationId": "org-ml"},
		}}
	}}
	server := api.serve(t)
	defer server.Close()

	meta := testClusterMeta(t, server.URL, time.Minute)
	var diags = resource.ImportStateResponse{}.Diagnostics
	org, ok := findProjectOrganization(context.Background(), meta, "cp-production", &diags)
	if !ok || org != "org-ml" {
		t.Fatalf("got %q %v (%v), want org-ml", org, ok, diags)
	}
}

// The contract promises an id is unique inside an organization, not across
// them. If two organizations hold the same id, taking the first would adopt
// the wrong one and let a later destroy delete it.
func TestProjectOrganizationLookupRefusesAnAmbiguousID(t *testing.T) {
	api := &projectAPI{list: func(*http.Request) map[string]any {
		return map[string]any{"totalCount": 2, "projects": []any{
			map[string]any{"id": "cp-production", "organizationId": "org-ml"},
			map[string]any{"id": "cp-production", "organizationId": "org-other"},
		}}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags = resource.ImportStateResponse{}.Diagnostics
	org, ok := findProjectOrganization(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		"cp-production", &diags)
	if ok || !diags.HasError() {
		t.Fatalf("an ambiguous id resolved to %q", org)
	}
	if d := diags.Errors()[0].Detail(); !strings.Contains(d, "org-ml") || !strings.Contains(d, "org-other") {
		t.Errorf("the error does not name both organizations: %q", d)
	}
}

// A list that leaves out `totalCount` still has to be read to the end: the
// second organization holding the id may be on the next page.
func TestProjectOrganizationLookupReadsPastAFullPage(t *testing.T) {
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		if r.URL.Query().Get("offset") != "0" {
			return map[string]any{"projects": []any{
				map[string]any{"id": "cp-production", "organizationId": "org-other"},
			}}
		}
		rows := []any{map[string]any{"id": "cp-production", "organizationId": "org-ml"}}
		for i := 1; i < catalogPageSize; i++ {
			rows = append(rows, map[string]any{"id": fmt.Sprintf("cp-production-%d", i), "organizationId": "org-ml"})
		}
		return map[string]any{"projects": rows}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags = resource.ImportStateResponse{}.Diagnostics
	org, ok := findProjectOrganization(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		"cp-production", &diags)
	if ok {
		t.Fatalf("stopped after one page and resolved to %q", org)
	}
	if d := diags.Errors()[0].Detail(); !strings.Contains(d, "org-ml, org-other") {
		t.Errorf("the error does not name both organizations in order: %q", d)
	}
}

// The list data source had the same one-page stop as the lookup: without
// `totalCount` it returned the first 500 projects as if they were all of them.
func TestProjectsListReadsPastAFullPageWithoutATotal(t *testing.T) {
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		if r.URL.Query().Get("offset") != "0" {
			return map[string]any{"projects": []any{map[string]any{"id": "p-last", "organizationId": "org-ml"}}}
		}
		var rows []any
		for i := 0; i < catalogPageSize; i++ {
			rows = append(rows, map[string]any{"id": fmt.Sprintf("p-%04d", i), "organizationId": "org-ml"})
		}
		return map[string]any{"projects": rows}
	}}
	server := api.serve(t)
	defer server.Close()

	ctx := context.Background()
	ds := &projectsDataSource{meta: testClusterMeta(t, server.URL, time.Minute)}
	var s datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &s)
	typ, ok := s.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("the schema is not an object")
	}
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		vals[name] = tftypes.NewValue(at, nil)
	}
	raw := tftypes.NewValue(typ, vals)
	resp := datasource.ReadResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Raw: raw, Schema: s.Schema}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var ids types.List
	resp.State.GetAttribute(ctx, path.Root("ids"), &ids)
	if got := len(ids.Elements()); got != catalogPageSize+1 {
		t.Errorf("%d projects, want %d", got, catalogPageSize+1)
	}
}

// The import lookup and the region check read the project list through the
// same offset pager as every other list, so the acceptance suite's smaller
// page reaches them too, and a project past the first page is still found.
func TestProjectLookupsPageWithTheLoweredLimit(t *testing.T) {
	was := OffsetPageLimit
	OffsetPageLimit = 2
	t.Cleanup(func() { OffsetPageLimit = was })
	rows := []any{
		map[string]any{"id": "cp-production-0", "organizationId": "org-ml", "region": "us-oregon-1"},
		map[string]any{"id": "cp-production-1", "organizationId": "org-ml", "region": "us-oregon-1"},
		map[string]any{"id": "cp-production-2", "organizationId": "org-ml", "region": "us-oregon-1"},
		map[string]any{"id": "cp-production-3", "organizationId": "org-ml", "region": "us-oregon-1"},
		map[string]any{"id": "cp-production", "organizationId": "org-ml", "region": "us-texas-1"},
	}
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
		if err != nil || offset > len(rows) {
			t.Errorf("offset=%q", r.URL.Query().Get("offset"))
			return map[string]any{"totalCount": len(rows), "projects": []any{}}
		}
		end := min(offset+OffsetPageLimit, len(rows))
		return map[string]any{"totalCount": len(rows), "projects": rows[offset:end]}
	}}
	server := api.serve(t)
	defer server.Close()
	meta := testClusterMeta(t, server.URL, time.Minute)

	var diags = resource.ImportStateResponse{}.Diagnostics
	if org, ok := findProjectOrganization(context.Background(), meta, "cp-production", &diags); !ok || org != "org-ml" {
		t.Errorf("lookup got %q %v (%v), want org-ml", org, ok, diags)
	}
	if region, ok := meta.projectRegion(context.Background(), "cp-production"); !ok || region != "us-texas-1" {
		t.Errorf("region check got %q %v, want us-texas-1", region, ok)
	}
	if len(api.calls) != 6 {
		t.Errorf("%d list calls, want three pages of two for each: %v", len(api.calls), api.calls)
	}
}

// At the bound the lookup can't tell whether another organization holds the
// id, and naming the organization is the way round that.
func TestProjectOrganizationLookupSaysHowToGetPastTheBound(t *testing.T) {
	rows := make([]any, catalogPageSize)
	for i := range rows {
		rows[i] = map[string]any{"id": fmt.Sprintf("cp-production-%d", i), "organizationId": "org-ml"}
	}
	api := &projectAPI{list: func(r *http.Request) map[string]any {
		// The next full-page offset is already outside the catalog budget.
		if r.URL.Query().Get("offset") == strconv.Itoa(catalogPageSize*maxCatalogPages) {
			return map[string]any{"projects": []any{}}
		}
		return map[string]any{"projects": rows}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags = resource.ImportStateResponse{}.Diagnostics
	_, ok := findProjectOrganization(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		"cp-production", &diags)
	if ok || !diags.HasError() {
		t.Fatal("a list that never ended resolved")
	}
	e := diags.Errors()[0]
	if e.Summary() != "The list of projects did not end" || !strings.Contains(e.Detail(), "Name the organization") {
		t.Errorf("got %q: %q, want the bound and how to get past it", e.Summary(), e.Detail())
	}
	if len(api.calls) != maxCatalogPages {
		t.Errorf("project lookup made %d requests, want %d full pages", len(api.calls), maxCatalogPages)
	}
}

func TestProjectOrganizationLookupSaysWhenNothingMatches(t *testing.T) {
	api := &projectAPI{list: func(*http.Request) map[string]any {
		return map[string]any{"totalCount": 1, "projects": []any{
			map[string]any{"id": "cp-production-old", "organizationId": "org-other"},
		}}
	}}
	server := api.serve(t)
	defer server.Close()

	var diags = resource.ImportStateResponse{}.Diagnostics
	_, ok := findProjectOrganization(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		"cp-production", &diags)
	if ok || !diags.HasError() {
		t.Fatalf("a missing project was found: %v", diags)
	}
	if d := diags.Errors()[0].Detail(); !strings.Contains(d, "cp-production") {
		t.Errorf("the error does not name the id: %q", d)
	}
}

// A successful create with an unreadable body is still an answer. The lookup
// stays absent to catch a client that drops that answer and sends it again.
func TestProjectCreateDoesNotResendAnUndecodableSuccess(t *testing.T) {
	posts, reads := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			posts++
			w.WriteHeader(http.StatusOK)
			if _, err := io.WriteString(w, `{"id":`); err != nil {
				t.Errorf("write: %v", err)
			}
		case http.MethodGet:
			reads++
			w.WriteHeader(http.StatusNotFound)
			if err := json.NewEncoder(w).Encode(projectError(http.StatusNotFound, "NOT_FOUND", "not found")); err != nil {
				t.Errorf("write: %v", err)
			}
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	r := &projectResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	plan := projectState(t, map[string]tftypes.Value{"region": str("local")})
	resp := resource.CreateResponse{State: plan}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan(plan)}, &resp)
	if posts != 1 {
		t.Errorf("POSTs = %d with %d lookups, want exactly one POST", posts, reads)
	}
}

// The platform answers 409 to a create under an id a project already holds.
// The create reads that id back, finds the project, and says how to import
// it, organization included, rather than report a bare conflict.
func TestProjectCreateOn409NamesTheImportOfTheOneThatExists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := http.StatusOK, projectBody("active", "", "")
		if r.Method == http.MethodPost {
			status, body = http.StatusConflict, projectError(http.StatusConflict, "CONFLICT", "conflict: the id is taken")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()
	r := &projectResource{meta: testClusterMeta(t, server.URL, time.Minute)}
	plan := projectState(t, map[string]tftypes.Value{"region": str("local")})
	resp := resource.CreateResponse{State: plan}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan(plan)}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a create the platform refused reported success")
	}
	if detail := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(detail, "terraform import <address> org-ml/cp-production") {
		t.Errorf("the refusal doesn't give the import of the project that exists:\n%s", detail)
	}
}
