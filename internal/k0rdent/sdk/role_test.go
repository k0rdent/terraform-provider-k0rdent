package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/iam"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestRoleSelectionCollectsEveryPageAndKeepsPermissionOrder(t *testing.T) {
	var offsets []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		offset := req.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		if req.URL.Query().Get("limit") != "2" {
			t.Errorf("unexpected role page query: %s", req.URL.RawQuery)
		}
		switch offset {
		case "0":
			return sdkJSONReply(http.StatusOK, `{"roles":[
				{"id":"z","displayName":"Compute Z","scopes":["project"],"permissions":["write","read"]},
				{"id":"o","displayName":"Compute O","scopes":["org"]}],"totalCount":4}`), nil
		case "2":
			return sdkJSONReply(http.StatusOK, `{"roles":[
				{"id":"a","displayName":"Compute A","scopes":["project"]},
				{"id":"s","displayName":"Storage S","scopes":["project"]}],"totalCount":4}`), nil
		default:
			t.Errorf("unexpected offset: %s", offset)
			return sdkJSONReply(http.StatusBadRequest, `{}`), nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	read := iam.RoleCatalogReader(func(ctx context.Context, query *k0rdent.ListRolesParams) (k0rdent.RolePage, error) {
		return client.ListRoles(ctx, "org", query)
	})
	selection := iam.RoleSelection{Scope: new(k0rdent.RoleScopesProject), DisplayName: regexp.MustCompile("^Compute")}
	got, stable, err := read.Select(t.Context(), selection, 2, 2, 1)
	if err != nil || !stable || len(got) != 2 || !slices.Equal(offsets, []string{"0", "2"}) {
		t.Fatalf("got roles %+v, stable %v, offsets %v, %v", got, stable, offsets, err)
	}
	if got[0].Id != "a" || got[1].Id != "z" || !slices.Equal(got[1].Permissions, []string{"write", "read"}) {
		t.Fatalf("role selection changed order or permissions: %+v", got)
	}
}

func TestRolesCheckOrganizationLinksWithoutDroppingOlderRows(t *testing.T) {
	const platformRole = `{"id":"iam-viewer","selfLink":"/v1/regions/global/iam/platform/roles/iam-viewer"}`
	for _, tc := range []struct {
		name, body string
		rows       int
		refused    bool
	}{
		{name: "absent collection", body: `{"totalCount":0}`},
		{name: "legacy and platform links", body: `{"roles":[{"id":"viewer"},` + platformRole + `]}`, rows: 2},
		{name: "organization link", body: `{"roles":[{"id":"viewer","selfLink":"https://example.test/prefix/v1/regions/global/organizations/org/iam/roles/viewer"}]}`, rows: 1},
		{name: "other organization", body: `{"roles":[` + platformRole + `,{"id":"viewer","selfLink":"/v1/regions/global/organizations/other/iam/roles/viewer"}],"totalCount":2}`, refused: true},
		{name: "other role", body: `{"roles":[{"id":"viewer","selfLink":"/v1/regions/global/organizations/org/iam/roles/admin"}]}`, refused: true},
		{name: "missing ID", body: `{"roles":[{"displayName":"Missing ID"}],"nextPageToken":"next"}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				answer := sdkJSONReply(http.StatusOK, tc.body)
				answer.Header.Set("X-Request-Id", "role-list")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListRoles(t.Context(), "org", nil)
			if tc.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listRoles" || failure.RequestID != "role-list" || page.Roles != nil || page.TotalCount != nil || page.NextPageToken != nil {
					t.Fatalf("list returned %+v, %v", page, err)
				}
				return
			}
			rows := 0
			if page.Roles != nil {
				rows = len(*page.Roles)
			}
			if err != nil || rows != tc.rows {
				t.Fatalf("list returned %+v, %v", page, err)
			}
		})
	}
}

func TestRoleIteratorStopsOnAnOrganizationMismatch(t *testing.T) {
	var offsets []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		offset := req.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		if offset == "0" {
			return sdkJSONReply(http.StatusOK, `{"roles":[{"id":"viewer"}],"offset":0,"limit":1,"totalCount":3}`), nil
		}
		answer := sdkJSONReply(http.StatusOK, `{"roles":[{"id":"admin","selfLink":"/v1/regions/global/organizations/other/iam/roles/admin"}],"offset":1,"limit":1,"totalCount":3}`)
		answer.Header.Set("X-Request-Id", "wrong-org")
		return answer, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var failures []error
	for role, err := range client.AllRoles(t.Context(), "org", &k0rdent.ListRolesParams{Offset: new(int32(0)), Limit: new(int32(1))}) {
		if err != nil {
			failures = append(failures, err)
		} else {
			ids = append(ids, role.Id)
		}
	}
	if !slices.Equal(ids, []string{"viewer"}) || !slices.Equal(offsets, []string{"0", "1"}) || len(failures) != 1 {
		t.Fatalf("role IDs %v, offsets %v, errors %v", ids, offsets, failures)
	}
	failure, ok := errors.AsType[*k0rdent.APIError](failures[0])
	if !ok || failure.Operation != "listRoles" || failure.RequestID != "wrong-org" {
		t.Fatalf("iterator returned %v", failures[0])
	}
}
