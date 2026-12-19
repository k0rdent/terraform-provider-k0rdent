package template_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

func TestRegionalCatalogSelectionPreservesDeprecatedOptionAndPages(t *testing.T) {
	const draft = k0rdent.ClusterTypeVersionStatusDraft
	const available = k0rdent.ClusterTypeVersionStatusAvailable
	rows := []k0rdent.ClusterTypeSummary{
		{Id: new("z"), DisplayName: "compute Z", Status: draft},
		{Id: new("b"), DisplayName: "other B", Status: draft},
		{Id: new("a"), DisplayName: "compute A", Status: draft},
		{Id: new("c"), DisplayName: "compute C", Status: available},
	}
	for _, test := range []struct {
		name      string
		status    k0rdent.ClusterTypeVersionStatus
		included  *bool
		wantParam *bool
		wantIDs   []string
	}{
		{name: "unfiltered status leaves option absent", wantIDs: []string{"a", "c", "z"}},
		{name: "available preserves explicit false", status: available, included: new(false), wantParam: new(false), wantIDs: []string{"c"}},
		{name: "draft includes deprecated catalog entries", status: draft, included: new(false), wantParam: new(true), wantIDs: []string{"a", "z"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			next := int32(0)
			read := template.CatalogReader(func(_ context.Context, query *k0rdent.ListClusterTypesParams) (k0rdent.ClusterTypePage, error) {
				if query.Offset == nil || *query.Offset != next || query.Limit == nil || *query.Limit != 2 || next >= int32(len(rows)) {
					t.Fatalf("unexpected pagination query: %+v", query)
				}
				got := query.IncludeDeprecated
				if (got == nil) != (test.wantParam == nil) || (got != nil && *got != *test.wantParam) {
					t.Fatalf("includeDeprecated = %v, want %v", got, test.wantParam)
				}
				start := next
				next += *query.Limit
				return k0rdent.ClusterTypePage{ClusterTypes: rows[start:next], TotalCount: new(int64(len(rows)))}, nil
			})
			selection := template.CatalogSelection{
				DisplayName: regexp.MustCompile("^compute"), Status: test.status, IncludeDeprecated: test.included,
			}
			selected, stable, err := read.Select(t.Context(), selection, 2, 3, 1)
			if err != nil || !stable || next != int32(len(rows)) {
				t.Fatalf("catalog read to offset %d, stable = %v, %v", next, stable, err)
			}
			var ids []string
			for _, row := range selected {
				ids = append(ids, *row.Id)
			}
			if !slices.Equal(ids, test.wantIDs) {
				t.Fatalf("selected IDs = %v, want %v", ids, test.wantIDs)
			}
		})
	}
}

func TestVersionDetailsFilterBeforeReadingAndCheckSnapshotNumbers(t *testing.T) {
	const scope = "/v1/regions/region/compute/cluster-types/sample/versions/"
	const olderID = "00000000-0000-4000-8000-000000000002"
	const newerID = "00000000-0000-4000-8000-000000000003"
	const excludedID = "00000000-0000-4000-8000-000000000004"
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "snapshot-number")
		var number int
		var id string
		switch r.URL.Path {
		case scope + newerID:
			number, id = 3, newerID
		case scope + olderID:
			number, id = 2, olderID
		default:
			t.Errorf("unexpected snapshot request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads.Add(1)
		_, _ = fmt.Fprintf(w, `{"id":"sample","versionId":%q,"version":%d,"selfLink":%q,"k8s":{"k0sVersion":"1.32.0"}}`,
			id, number, r.URL.Path)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	history := []k0rdent.ClusterTypeVersion{
		{VersionId: new(uuid.MustParse(newerID)), Version: new(int32(3)), DisplayName: "published newer"},
		{VersionId: new(uuid.MustParse(excludedID)), Version: new(int32(4)), DisplayName: "draft"},
		{DisplayName: "published legacy"},
		{VersionId: new(uuid.MustParse(olderID)), Version: new(int32(2)), DisplayName: "published older"},
	}
	reader := template.Reader{Wire: wire}
	filter := regexp.MustCompile("^published")
	rows, err := reader.DescribeVersions(t.Context(), "region", "sample", history, filter)
	if err != nil || reads.Load() != 2 || len(rows) != 3 {
		t.Fatalf("catalog returned %d rows after %d snapshot reads: %v", len(rows), reads.Load(), err)
	}
	if rows[0].History.DisplayName != "published legacy" || rows[0].SelfLink != nil || rows[0].K0sVersion != nil ||
		rows[1].History.DisplayName != "published older" || rows[2].History.DisplayName != "published newer" {
		t.Fatalf("unexpected history order or legacy metadata: %+v", rows)
	}
	if rows[1].SelfLink == nil || *rows[1].SelfLink != scope+olderID ||
		rows[1].K0sVersion == nil || *rows[1].K0sVersion != "1.32.0" {
		t.Fatalf("snapshot metadata missing from the older entry: %+v", rows[1])
	}

	history[3].Version = new(int32(8))
	rows, err = reader.DescribeVersions(t.Context(), "region", "sample", history, filter)
	var failure *k0rdent.APIError
	if rows != nil || reads.Load() != 4 || !errors.As(err, &failure) || failure.RequestID != "snapshot-number" ||
		failure.Message != "response reports a different cluster type version number" {
		t.Fatalf("inconsistent snapshot returned %d rows after %d reads: %v", len(rows), reads.Load(), err)
	}
}

func TestClusterTypeCatalogChecksIdentityAndKeepsOlderSummaries(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		rows       int
		refused    bool
	}{
		{name: "empty page", body: `{"clusterTypes":[]}`},
		{name: "legacy summary", body: `{"clusterTypes":[{"id":"sample","status":"newer-status"}]}`, rows: 1},
		{name: "matching route", body: `{"clusterTypes":[{"id":"sample","selfLink":"https://example.test/prefix/v1/regions/region/compute/cluster-types/sample"}]}`, rows: 1},
		{name: "missing collection", body: `{"totalCount":0}`, refused: true},
		{name: "wrong region", body: `{"clusterTypes":[{"id":"good"},{"id":"sample","selfLink":"/v1/regions/other/compute/cluster-types/sample"}],"totalCount":2}`, refused: true},
		{name: "wrong ID", body: `{"clusterTypes":[{"id":"sample","selfLink":"/v1/regions/region/compute/cluster-types/other"}]}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", "cluster-type-list")
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			t.Cleanup(server.Close)
			client, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			catalog := template.Reader{Wire: client}
			page, err := catalog.ListClusterTypes(t.Context(), "region", nil)
			if tc.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listClusterTypes" || failure.RequestID != "cluster-type-list" || page.ClusterTypes != nil || page.TotalCount != nil {
					t.Fatalf("list returned %+v, %v", page, err)
				}
				return
			}
			if err != nil || page.ClusterTypes == nil || len(page.ClusterTypes) != tc.rows {
				t.Fatalf("list returned %+v, %v", page, err)
			}
		})
	}
}

func TestHiddenClusterTypesOnEitherCatalog(t *testing.T) {
	for _, key := range []string{"includeDeprecated", "includeUnavailable"} {
		t.Run(key, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := `{"clusterTypes":[]}`
				if r.URL.Query().Get(key) == "true" {
					body = `{"clusterTypes":[{"id":"hidden","status":"draft"}]}`
				}
				if _, err := io.WriteString(w, body); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			catalog := template.Reader{Wire: client}
			for _, include := range []*bool{nil, new(false), new(true)} {
				page, err := catalog.ListClusterTypes(t.Context(), "region", &k0rdent.ListClusterTypesParams{IncludeDeprecated: include})
				if err != nil || (len(page.ClusterTypes) == 1) != (include != nil && *include) {
					t.Fatalf("hidden rows %d, error %v", len(page.ClusterTypes), err)
				}
			}
		})
	}
}
