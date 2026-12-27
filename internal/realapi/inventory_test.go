package realapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestInventoryListDecodeRows(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, field, body, wantError string
	}{
		{name: "omitted optional list", field: "fileStores", body: `{}`},
		{name: "omitted optional list with zero total", field: "fileStores", body: `{"totalCount":0}`},
		{name: "empty optional list", field: "fileStores", body: `{"fileStores":[]}`},
		{name: "null optional list", field: "fileStores", body: `{"fileStores":null}`, wantError: "no valid fileStores list"},
		{name: "malformed optional list", field: "fileStores", body: `{"fileStores":{}}`, wantError: "no valid fileStores list"},
		{name: "omitted optional list with another page", field: "fileStores", body: `{"nextPageToken":"next"}`, wantError: "no valid fileStores list"},
		{name: "omitted optional list with remaining rows", field: "fileStores", body: `{"totalCount":1}`, wantError: "no valid fileStores list"},
		{name: "omitted clusters", field: "clusters", body: `{}`, wantError: "no valid clusters list"},
		{name: "omitted clusters with zero total", field: "clusters", body: `{"totalCount":0}`, wantError: "no valid clusters list"},
		{name: "omitted clusters with remaining rows", field: "clusters", body: `{"totalCount":1}`, wantError: "no valid clusters list"},
		{name: "empty clusters", field: "clusters", body: `{"clusters":[]}`},
		{name: "null clusters", field: "clusters", body: `{"clusters":null}`},
		{name: "malformed clusters", field: "clusters", body: `{"clusters":{}}`, wantError: "no valid clusters list"},
		{name: "omitted instance groups", field: "instanceGroups", body: `{}`, wantError: "no valid instanceGroups list"},
		{name: "omitted instance groups with zero total", field: "instanceGroups", body: `{"totalCount":0}`, wantError: "no valid instanceGroups list"},
		{name: "omitted instance groups with remaining rows", field: "instanceGroups", body: `{"totalCount":1}`, wantError: "no valid instanceGroups list"},
		{name: "empty instance groups", field: "instanceGroups", body: `{"instanceGroups":[]}`},
		{name: "null instance groups", field: "instanceGroups", body: `{"instanceGroups":null}`},
		{name: "malformed instance groups", field: "instanceGroups", body: `{"instanceGroups":{}}`, wantError: "no valid instanceGroups list"},
		{name: "missing required list", field: "securityGroups", body: `{}`, wantError: "no valid securityGroups list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var page map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tt.body), &page); err != nil {
				t.Fatal(err)
			}
			rows, err := (inventoryList{path: "/test", field: tt.field}).decodeRows(page)
			if tt.wantError == "" && err != nil {
				t.Fatalf("decodeRows returned %v for a valid empty envelope", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("decodeRows returned rows=%v err=%v, want an error containing %q", rows, err, tt.wantError)
			}
		})
	}
}

func TestInventoryOffsetPagesStopAtReportedTotal(t *testing.T) {
	t.Parallel()
	pages := []string{
		`{"clusters":[{"id":"first"}],"totalCount":2}`,
		`{"clusters":[{"id":"second"}],"totalCount":2}`,
	}
	calls := 0
	list := inventoryList{
		path: "/clusters", field: "clusters", offset: true,
		call: func(_ context.Context, query inventoryQuery) (*http.Response, error) {
			if calls >= len(pages) {
				t.Fatal("read a page after the reported total")
			}
			if query.offset == nil || int(*query.offset) != calls {
				t.Fatalf("page %d requested with offset %v", calls, query.offset)
			}
			response, err := catalogResponse(pages[calls])
			calls++
			return response, err
		},
	}
	rows, err := list.rows(t.Context())
	if err != nil || calls != len(pages) || len(rows) != 2 || rows[0].ID != "first" || rows[1].ID != "second" {
		t.Fatalf("read %d pages with rows %+v and error %v", calls, rows, err)
	}
}
