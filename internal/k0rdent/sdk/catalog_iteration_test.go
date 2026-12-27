package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestAllOrganizationsPagination(t *testing.T) {
	params := func(style string) *k0rdent.ListOrganizationsParams {
		p := &k0rdent.ListOrganizationsParams{Search: new("team")}
		switch style {
		case "cursor":
			p.PageToken, p.PageSize = new("start"), new(2)
		case "without total":
			p.Limit, p.IncludeTotal = new(k0rdent.Limit(2)), new(false)
		case "offset":
			p.Offset, p.Limit = new(k0rdent.Offset(4)), new(k0rdent.Limit(3))
		}
		return p
	}
	checkCatalogIteration(t, "organizations", "listOrganizations", "search=team", params,
		(*sdk.Client).AllOrganizations, func(row k0rdent.Organization) *string { return row.Id })
}

func TestAllProjectsPagination(t *testing.T) {
	params := func(style string) *k0rdent.ListProjectsParams {
		p := &k0rdent.ListProjectsParams{OrganizationId: new("org"), Region: new("us-texas-1")}
		switch style {
		case "cursor":
			p.PageToken, p.PageSize = new("start"), new(2)
		case "without total":
			p.Limit, p.IncludeTotal = new(k0rdent.Limit(2)), new(false)
		case "offset":
			p.Offset, p.Limit = new(k0rdent.Offset(4)), new(k0rdent.Limit(3))
		}
		return p
	}
	checkCatalogIteration(t, "projects", "listProjects", "organizationId=org&region=us-texas-1", params,
		(*sdk.Client).AllProjects, func(row k0rdent.Project) *string { return row.Id })
}

type catalogPages struct {
	style             string
	queries, metadata [2]string
}

func checkCatalogIteration[P, T any](t *testing.T, collection, operation, filters string, params func(string) *P,
	all func(*sdk.Client, context.Context, *P, ...k0rdent.RequestEditorFn) iter.Seq2[T, error], id func(T) *string) {
	t.Helper()
	for _, pages := range []catalogPages{
		{
			style:    "default",
			queries:  [2]string{"offset=0", "offset=2"},
			metadata: [2]string{`"offset":0,"limit":50,"totalCount":3`, `"offset":2,"limit":50,"totalCount":3`},
		},
		{
			// The total promises another row even though the first page is short.
			style:    "offset",
			queries:  [2]string{"offset=4&limit=3", "offset=6&limit=3"},
			metadata: [2]string{`"offset":4,"limit":3,"totalCount":7`, `"offset":6,"limit":3,"totalCount":7`},
		},
		{
			style:    "without total",
			queries:  [2]string{"offset=0&limit=2&includeTotal=false", "offset=2&limit=2&includeTotal=false"},
			metadata: [2]string{`"offset":0,"limit":2`, `"offset":2,"limit":2`},
		},
		{
			style:    "cursor",
			queries:  [2]string{"pageToken=start&pageSize=2", "pageToken=next%2B%2F%3D&pageSize=2"},
			metadata: [2]string{`"nextPageToken":"next+/="`, ""},
		},
	} {
		for _, outcome := range []catalogOutcome{
			{name: "complete", ids: []string{"team-a", "team-b", "team-c"}, calls: 2},
			{name: "break", ids: []string{"team-a"}, calls: 1, stopEarly: true},
			{name: "second page error", ids: []string{"team-a", "team-b"}, calls: 2, wantError: true},
		} {
			t.Run(pages.style+"/"+outcome.name, func(t *testing.T) {
				script := catalogScript{pages: pages, collection: collection, filters: filters, failSecond: outcome.wantError}
				client := script.client(t)
				query := params(pages.style)
				seq := all(client, t.Context(), query)
				if script.calls != 0 {
					t.Fatal("fetched a page before iteration")
				}
				checkCatalogResults(t, seq, id, operation, outcome)
				if script.calls != outcome.calls {
					t.Errorf("got %d requests, want %d", script.calls, outcome.calls)
				}
				if !reflect.DeepEqual(query, params(pages.style)) {
					t.Error("iteration changed the caller's parameters")
				}
			})
		}
	}
}

type catalogScript struct {
	pages               catalogPages
	collection, filters string
	failSecond          bool
	calls               int
}

func (s *catalogScript) client(t *testing.T) *sdk.Client {
	t.Helper()
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		return s.reply(t, req)
	})))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (s *catalogScript) reply(t *testing.T, req *http.Request) (*http.Response, error) {
	t.Helper()
	i := s.calls
	s.calls++
	if i >= len(s.pages.queries) {
		t.Errorf("unexpected request %s", req.URL)
		return sdkJSONReply(http.StatusBadRequest, `{}`), nil
	}
	want, err := url.ParseQuery(s.filters + "&" + s.pages.queries[i])
	if err != nil {
		return nil, err
	}
	if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/global/"+s.collection || !reflect.DeepEqual(req.URL.Query(), want) {
		t.Errorf("page %d: got %s %s, want GET %s with %v", i+1, req.Method, req.URL, s.collection, want)
	}
	if i == 1 && s.failSecond {
		return sdkJSONReply(http.StatusBadRequest, `{"error":{"code":400,"message":"invalid page"}}`), nil
	}
	rows := `[{"id":"team-a"},{"id":"team-b"}]`
	if i == 1 {
		rows = `[{"id":"team-c"}]`
	}
	metadata := s.pages.metadata[i]
	if metadata != "" {
		metadata = "," + metadata
	}
	return sdkJSONReply(http.StatusOK, fmt.Sprintf(`{"%s":%s%s}`, s.collection, rows, metadata)), nil
}

type catalogOutcome struct {
	name                 string
	ids                  []string
	calls                int
	stopEarly, wantError bool
}

func checkCatalogResults[T any](t *testing.T, seq iter.Seq2[T, error], id func(T) *string, operation string, want catalogOutcome) {
	t.Helper()
	var ids []string
	failed := false
	for row, err := range seq {
		if failed {
			t.Fatal("iterator yielded again after an error")
		}
		if err != nil {
			checkCatalogError(t, operation, id(row), err)
			failed = true
			continue
		}
		if id(row) == nil {
			t.Fatal("missing item ID")
		}
		ids = append(ids, *id(row))
		if want.stopEarly {
			break
		}
	}
	if failed != want.wantError || !slices.Equal(ids, want.ids) {
		t.Fatalf("got IDs %v and error=%t, want %v and error=%t", ids, failed, want.ids, want.wantError)
	}
}

func checkCatalogError(t *testing.T, operation string, id *string, err error) {
	t.Helper()
	api, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || api.StatusCode != http.StatusBadRequest || api.Operation != operation || id != nil {
		t.Fatalf("unexpected error result for %s: ID %v, error %v", operation, id, err)
	}
}
