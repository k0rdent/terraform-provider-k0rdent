package sdk_test

import (
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestGetShareTypeChecksReportedIdentity(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		refused     bool
	}{
		{name: "matching", reply: `{"id":"fast","selfLink":"https://example.test/api/v1/regions/east/storage/share-types/fast","state":"new","maxCapacityGiB":5000000000}`},
		{name: "missing ID", reply: `{}`, refused: true},
		{name: "different ID", reply: `{"id":"slow"}`, refused: true},
		{name: "different region", reply: `{"id":"fast","selfLink":"/v1/regions/west/storage/share-types/fast"}`, refused: true},
		{name: "different link ID", reply: `{"id":"fast","selfLink":"/v1/regions/east/storage/share-types/slow"}`, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/east/storage/share-types/fast" {
					t.Fatalf("unexpected request %s", req.URL)
				}
				answer := sdkJSONReply(http.StatusOK, test.reply)
				answer.Header.Set("X-Request-Id", "share-type-read")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			row, err := client.GetShareType(t.Context(), "east", "fast")
			if test.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "getShareType" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "share-type-read" || !reflect.DeepEqual(row, k0rdent.ShareType{}) {
					t.Fatalf("read returned %+v and %v", row, err)
				}
				return
			}
			if err != nil || row.Id == nil || *row.Id != "fast" || row.State == nil || *row.State != "new" ||
				row.MaxCapacityGiB == nil || *row.MaxCapacityGiB != 5000000000 {
				t.Fatalf("read returned %+v and %v", row, err)
			}
		})
	}
}

func TestListShareTypesChecksRowsWithoutRequiringACollection(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		refused     bool
	}{
		{name: "omitted collection", reply: `{}`},
		{name: "missing ID in second row", reply: `{"shareTypes":[{"id":"fast"},{}],"nextPageToken":"more"}`, refused: true},
		{name: "link in another region", reply: `{"shareTypes":[{"id":"fast","selfLink":"/v1/regions/west/storage/share-types/fast"}],"nextPageToken":"more"}`, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				answer := sdkJSONReply(http.StatusOK, test.reply)
				answer.Header.Set("X-Request-Id", "share-type-list")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListShareTypes(t.Context(), "east", nil)
			if page.ShareTypes != nil || page.NextPageToken != nil {
				t.Fatalf("list returned parts of a rejected page: %+v", page)
			}
			if test.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listShareTypes" || failure.RequestID != "share-type-list" {
					t.Fatalf("list returned %v", err)
				}
			} else if err != nil {
				t.Fatalf("list rejected a valid empty response: %v", err)
			}
		})
	}
}
