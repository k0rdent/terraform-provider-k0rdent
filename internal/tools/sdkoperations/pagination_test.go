package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestBindPaginationUsesTheContractArrayAndCursor(t *testing.T) {
	params := reflect.TypeFor[struct{ PageToken *string }]()
	page := reflect.TypeFor[struct {
		Items         []string `json:"items"`
		NextPageToken *string  `json:"nextPageToken,omitempty"`
	}]()
	got, err := bindPagination(binding{name: "ListItems", method: http.MethodGet, params: params, page: page}, map[string]string{})
	if err != nil || got == nil || got.items != "Items" || got.requiredArray != "items" ||
		got.element != "string" || got.queryCursor != "PageToken" || got.nextCursor != "NextPageToken" {
		t.Fatalf("pagination binding = %+v, error = %v", got, err)
	}
}

func TestBindPaginationRefusesAmbiguousItemsAndTheWrongCursor(t *testing.T) {
	tests := []struct {
		page    reflect.Type
		problem string
	}{
		{reflect.TypeFor[struct{ Items, Extras []string }](), "ambiguous item arrays"},
		{reflect.TypeFor[struct {
			Items         []string
			NextPageToken *int
		}](), "unsupported cursor paging fields"},
	}
	for _, test := range tests {
		params := reflect.TypeFor[struct{ PageToken *string }]()
		got, err := bindPagination(binding{name: "ListItems", method: http.MethodGet, params: params, page: test.page}, map[string]string{})
		if got != nil || err == nil || !strings.Contains(err.Error(), test.problem) {
			t.Errorf("pagination binding = %+v, error = %v, want %s", got, err, test.problem)
		}
	}
}
