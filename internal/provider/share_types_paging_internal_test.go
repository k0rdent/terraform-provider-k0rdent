package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestShareTypesReadsPastEmptyPages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offsets []int
	}{
		{"two short pages", []int{0, catalogPageSize}},
		{"empty middle page", []int{0, catalogPageSize, 2 * catalogPageSize}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			last := tc.offsets[len(tc.offsets)-1]
			meta := shareTypePages(t, tc.offsets, func(offset int) map[string]any {
				rows := []any{}
				switch offset {
				case 0:
					rows = append(rows, map[string]any{"id": "archive"})
				case last:
					rows = append(rows, map[string]any{"id": "general"})
				}
				return map[string]any{"offset": offset, "limit": catalogPageSize, "totalCount": last + 1, "shareTypes": rows}
			})
			resp := readTestDataSource(t, &shareTypesDataSource{dataSourceBase: dataSourceBase{meta: meta}}, nil)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics.Errors())
			}
			var data shareTypesModel
			if ds := resp.State.Get(t.Context(), &data); ds.HasError() {
				t.Fatal(ds)
			}
			assertShareTypeCatalog(t, data)
		})
	}
}

func assertShareTypeCatalog(t *testing.T, data shareTypesModel) {
	t.Helper()
	ids := data.IDs
	var rows []string
	for _, row := range data.ShareTypes {
		rows = append(rows, row.ID.ValueString())
	}
	want := []string{"archive", "general"}
	if !slices.Equal(ids, want) || !slices.Equal(rows, want) {
		t.Errorf("ids = %v, share types = %v, want %v in both", ids, rows, want)
	}
}

func TestShareTypesRefusesPartialCatalog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offsets []int
		change  func(map[string]any)
		want    string
	}{
		{"missing total", []int{0}, func(page map[string]any) { delete(page, "totalCount") }, "reported total"},
		{"unexpected cursor", []int{0, catalogPageSize}, func(page map[string]any) { page["nextPageToken"] = "more" }, "continuation cursor"},
		{"changed total", []int{0, catalogPageSize}, func(page map[string]any) { page["totalCount"] = catalogPageSize + 2 }, "reported total changed"},
		{"wrong offset", []int{0, catalogPageSize}, func(page map[string]any) { page["offset"] = 0 }, "requested offset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := shareTypePages(t, tc.offsets, func(offset int) map[string]any {
				page := map[string]any{
					"offset": offset, "limit": catalogPageSize, "totalCount": catalogPageSize + 1,
					"shareTypes": []any{map[string]any{"id": fmt.Sprintf("class-%d", offset)}},
				}
				if offset == tc.offsets[len(tc.offsets)-1] {
					tc.change(page)
				}
				return page
			})
			rows, ds := listShareTypes(t.Context(), meta, "test")
			if rows != nil || len(ds.Errors()) != 1 || !strings.Contains(ds.Errors()[0].Detail(), tc.want) {
				t.Fatalf("got %v and %v, want no rows and an error containing %q", rows, ds, tc.want)
			}
		})
	}
}

func TestShareTypesStopsAtCatalogPageBudget(t *testing.T) {
	offsets := make([]int, maxCatalogPages)
	for i := range offsets {
		offsets[i] = i * catalogPageSize
	}
	meta := shareTypePages(t, offsets, func(offset int) map[string]any {
		return map[string]any{"offset": offset, "limit": catalogPageSize, "totalCount": maxCatalogRows + 1, "shareTypes": []any{}}
	})
	rows, ds := listShareTypes(t.Context(), meta, "test")
	if rows != nil || len(ds.Errors()) != 1 || ds.Errors()[0].Summary() != "The list of storage share types did not end" {
		t.Fatalf("got %v and %v, want only a page limit error", rows, ds)
	}
}

func shareTypePages(t *testing.T, offsets []int, page func(int) map[string]any) *Meta {
	t.Helper()
	calls := 0
	transport := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/test/storage/share-types" || calls >= len(offsets) {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		offset := offsets[calls]
		calls++
		want := fmt.Sprintf("includeTotal=true&limit=%d&offset=%d", catalogPageSize, offset)
		if got := req.URL.Query().Encode(); got != want {
			t.Fatalf("request %d sent %q, want %q", calls, got, want)
		}
		w := httptest.NewRecorder()
		writeTestJSON(t, w, http.StatusOK, page(offset))
		return w.Result(), nil
	})
	t.Cleanup(func() {
		if calls != len(offsets) {
			t.Errorf("got %d requests, want offsets %v", calls, offsets)
		}
	})
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	return &Meta{Client: client, Region: "test", Project: "test"}
}
