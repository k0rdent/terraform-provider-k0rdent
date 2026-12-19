package sdk_test

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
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
		name, reply, problem string
		wantArray            bool
	}{
		{name: "omitted collection", reply: `{}`},
		{name: "empty collection", reply: `{"shareTypes":[]}`, wantArray: true},
		{name: "null collection", reply: `{"shareTypes":null}`, problem: "response shareTypes must be an array"},
		{name: "missing ID in second row", reply: `{"shareTypes":[{"id":"fast"},{}],"nextPageToken":"more"}`, problem: "share type without an ID"},
		{name: "link in another region", reply: `{"shareTypes":[{"id":"fast","selfLink":"/v1/regions/west/storage/share-types/fast"}],"nextPageToken":"more"}`, problem: "self link disagrees"},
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
			if test.problem != "" {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listShareTypes" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "share-type-list" || !strings.Contains(failure.Message, test.problem) ||
					!reflect.DeepEqual(page, k0rdent.ShareTypePage{}) {
					t.Fatalf("list returned %+v and %v, want empty page and typed error containing %q", page, err, test.problem)
				}
				return
			}
			if err != nil || page.NextPageToken != nil || (page.ShareTypes != nil) != test.wantArray ||
				(page.ShareTypes != nil && len(*page.ShareTypes) != 0) {
				t.Fatalf("list returned %+v and %v, want an empty page with array present %t", page, err, test.wantArray)
			}
		})
	}
}

func TestShareTypesRejectMixedPagingBeforeTransport(t *testing.T) {
	for _, test := range []struct {
		name   string
		params k0rdent.ListShareTypesParams
	}{
		{"offset with token", k0rdent.ListShareTypesParams{Offset: new(int32(0)), PageToken: new("resume/+")}},
		{"limit with page size", k0rdent.ListShareTypesParams{Limit: new(int32(1)), PageSize: new(0)}},
		{"includeTotal with empty token", k0rdent.ListShareTypesParams{IncludeTotal: new(false), PageToken: new("")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("mixed paging reached transport: %s", req.URL)
				return nil, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			checkError := func(err error) {
				t.Helper()
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listShareTypes" || failure.StatusCode != 0 ||
					!strings.Contains(failure.Error(), "mix cursor and offset parameters") {
					t.Fatalf("got %v, want a typed request error", err)
				}
			}
			page, err := client.ListShareTypes(t.Context(), "east", &test.params)
			checkError(err)
			if !reflect.DeepEqual(page, k0rdent.ShareTypePage{}) {
				t.Fatalf("list returned a page: %+v", page)
			}
			yields := 0
			for row, err := range client.AllShareTypes(t.Context(), "east", &test.params) {
				yields++
				checkError(err)
				if !reflect.DeepEqual(row, k0rdent.ShareType{}) {
					t.Fatalf("iterator returned a row: %+v", row)
				}
			}
			if yields != 1 {
				t.Fatalf("iterator yielded %d times, want one error", yields)
			}
		})
	}
}

func TestShareTypeOffsetReadsRejectContinuationCursors(t *testing.T) {
	for _, test := range []struct {
		name, value, reply string
		params             k0rdent.ListShareTypesParams
	}{
		{"offset", "0", `{"shareTypes":[{"id":"fast"}],"nextPageToken":"more"}`, k0rdent.ListShareTypesParams{Offset: new(int32(0))}},
		{"limit", "1", `{"shareTypes":[{"id":"fast"}],"nextPageToken":"more"}`, k0rdent.ListShareTypesParams{Limit: new(int32(1))}},
		{"includeTotal", "false", `{"nextPageToken":"more"}`, k0rdent.ListShareTypesParams{IncludeTotal: new(false)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				q := req.URL.Query()
				if q.Get(test.name) != test.value || q.Has("pageToken") || q.Has("pageSize") || calls > 2 {
					t.Fatalf("request %d sent %s", calls, q.Encode())
				}
				answer := sdkJSONReply(http.StatusOK, test.reply)
				answer.Header.Set("X-Request-Id", "share-type-paging")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			checkError := func(err error) {
				t.Helper()
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listShareTypes" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "share-type-paging" || !strings.Contains(failure.Message, "continuation cursor") {
					t.Fatalf("got %v, want typed paging error with request ID", err)
				}
			}
			page, err := client.ListShareTypes(t.Context(), "east", &test.params)
			checkError(err)
			if !reflect.DeepEqual(page, k0rdent.ShareTypePage{}) {
				t.Fatalf("list returned parts of a rejected page: %+v", page)
			}
			yielded := 0
			for row, err := range client.AllShareTypes(t.Context(), "east", &test.params) {
				yielded++
				checkError(err)
				if !reflect.DeepEqual(row, k0rdent.ShareType{}) {
					t.Fatalf("iterator returned a row from a rejected page: %+v", row)
				}
			}
			if yielded != 1 || calls != 2 {
				t.Fatalf("iterator yielded %d times after %d total requests", yielded, calls)
			}
		})
	}
}

func TestAllShareTypesResumesAnExplicitCursor(t *testing.T) {
	const start, next = "start/+", "next/+"
	var tokens []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		if len(q) != 2 || q.Get("pageSize") != "1" || len(tokens) == 2 {
			t.Fatalf("unexpected cursor request %s", q.Encode())
		}
		tokens = append(tokens, q.Get("pageToken"))
		if len(tokens) == 1 {
			return sdkJSONReply(http.StatusOK, `{"nextPageToken":"`+next+`"}`), nil
		}
		return sdkJSONReply(http.StatusOK, `{"shareTypes":[{"id":"fast"}]}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	params := k0rdent.ListShareTypesParams{PageToken: new(start), PageSize: new(1)}
	var ids []string
	for row, err := range client.AllShareTypes(t.Context(), "east", &params) {
		if err != nil || row.Id == nil {
			t.Fatalf("walk returned %+v, %v", row, err)
		}
		ids = append(ids, *row.Id)
	}
	if !slices.Equal(tokens, []string{start, next}) || !slices.Equal(ids, []string{"fast"}) || *params.PageToken != start {
		t.Fatalf("walk sent tokens %v, returned IDs %v and left params %+v", tokens, ids, params)
	}
}
