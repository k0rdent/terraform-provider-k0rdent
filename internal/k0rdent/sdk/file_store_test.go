package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestAllShareTypesUsesCursorPagingByDefault(t *testing.T) {
	const next = "share/+next"
	var queries []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query().Encode()
		queries = append(queries, query)
		switch query {
		case "":
			return sdkJSONReply(http.StatusOK, `{"shareTypes":[{"id":"archive"}],"nextPageToken":"`+next+`"}`), nil
		case (url.Values{"pageToken": {next}}).Encode():
			return sdkJSONReply(http.StatusOK, `{"shareTypes":[{"id":"general"}]}`), nil
		default:
			t.Fatalf("unexpected default share-type query %q", req.URL.RawQuery)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for row, err := range client.AllShareTypes(t.Context(), "us-texas-1", nil) {
		if err != nil || row.Id == nil {
			t.Fatalf("share type without an ID or with an error: %+v, %v", row, err)
		}
		ids = append(ids, *row.Id)
	}
	if len(queries) != 2 || !slices.Equal(ids, []string{"archive", "general"}) {
		t.Fatalf("share types = %v, queries = %v", ids, queries)
	}
}

func TestAllShareTypesAdvancesByThePageLimit(t *testing.T) {
	pages := []struct{ offset, body string }{
		{"0", `{"offset":0,"limit":2,"totalCount":7,"shareTypes":[{"id":"archive"}]}`},
		{"2", `{"offset":2,"limit":2,"totalCount":7,"shareTypes":[]}`},
		{"4", `{"offset":4,"limit":2,"totalCount":7}`},
		{"6", `{"offset":6,"limit":2,"totalCount":7,"shareTypes":[{"id":"high-speed"}]}`},
	}
	calls := 0
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		if calls >= len(pages) || q.Get("offset") != pages[calls].offset || q.Get("limit") != "2" {
			t.Fatalf("request %d sent %s", calls+1, q.Encode())
		}
		page := pages[calls]
		calls++
		return sdkJSONReply(http.StatusOK, page.body), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	params := &k0rdent.ListShareTypesParams{Limit: new(int32(2))}
	var ids []string
	for row, err := range client.AllShareTypes(t.Context(), "us-texas-1", params) {
		if err != nil || row.Id == nil {
			t.Fatalf("share type without an ID or with an error: %+v, %v", row, err)
		}
		ids = append(ids, *row.Id)
	}
	if calls != len(pages) || !slices.Equal(ids, []string{"archive", "high-speed"}) || params.Offset != nil {
		t.Fatalf("share types %v after %d calls, caller offset %v", ids, calls, params.Offset)
	}
}

func TestAllShareTypesReportsAnUnknownOffsetTotal(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if q := req.URL.Query(); q.Get("offset") != "0" || q.Get("includeTotal") != "false" {
			t.Fatalf("unexpected share type query %s", q.Encode())
		}
		return sdkJSONReply(http.StatusOK, `{"offset":0,"limit":2,"shareTypes":[{"id":"archive"}]}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListShareTypes(t.Context(), "us-texas-1", &k0rdent.ListShareTypesParams{Offset: new(int32(0)), IncludeTotal: new(false)})
	if err != nil || page.TotalCount != nil || page.ShareTypes == nil || len(*page.ShareTypes) != 1 {
		t.Fatalf("single share type page = %+v, %v without a total", page, err)
	}
	var failures []error
	for row, err := range client.AllShareTypes(t.Context(), "us-texas-1", &k0rdent.ListShareTypesParams{IncludeTotal: new(false)}) {
		if err == nil || row.Id != nil {
			t.Fatalf("share type history returned %+v, %v without a total", row, err)
		}
		failures = append(failures, err)
	}
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "reported total") {
		t.Fatalf("share type history gave %v, want one missing total error", failures)
	}
}

func TestShareTypeCatalogAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	options := []k0rdent.Option{
		k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)),
	}
	client, err := sdk.New(server.Endpoint(), options...)
	if err != nil {
		t.Fatal(err)
	}
	const region = "us-texas-1"
	for _, params := range []*k0rdent.ListShareTypesParams{nil, {Limit: new(int32(1))}} {
		var ids []string
		for row, err := range client.AllShareTypes(t.Context(), region, params) {
			if err != nil || row.Id == nil {
				t.Fatalf("share type without an ID or with an error: %+v, %v", row, err)
			}
			ids = append(ids, *row.Id)
		}
		if !slices.Equal(ids, []string{"archive", "general", "high-speed"}) {
			t.Fatalf("share type IDs = %v", ids)
		}
	}
	row, err := client.GetShareType(t.Context(), region, "high-speed")
	if err != nil || row.Id == nil || *row.Id != "high-speed" || row.MaxCapacityGiB == nil || *row.MaxCapacityGiB != 8192 {
		t.Fatalf("share type detail returned %+v, %v", row, err)
	}
	wire, err := k0rdent.New(server.Endpoint(), options...)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := wire.ListShareTypesWithResponse(t.Context(), region, &k0rdent.ListShareTypesParams{Offset: new(int32(0)), PageSize: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	err = k0rdent.CheckResponse(answer.HTTPResult())
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("mixed paging styles returned %v", err)
	}
}

func TestAllFileStoresStopsEndlessEmptyCursorPages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	calls := 0
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		body := fmt.Sprintf(`{"fileStores":[],"nextPageToken":"cursor-%d"}`, calls)
		return sdkJSONReply(http.StatusOK, body), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	var failures []error
	for store, err := range client.AllFileStores(ctx, "region", "project", nil) {
		if err == nil || store.Id != "" {
			t.Fatalf("empty cursor walk returned %+v, %v", store, err)
		}
		failures = append(failures, err)
	}
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "page limit") || calls != 1000 {
		t.Fatalf("endless cursor walk returned %v after %d pages, want one page limit error after 1000 pages", failures, calls)
	}
}

func TestAllFileStoresPagesAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var queries []url.Values
	transport := spectest.CheckedTransport(t, server.Endpoint(), func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/storage/file-stores") {
			queries = append(queries, req.URL.Query())
		}
		return server.RoundTrip(req)
	}, nil)
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	const region, project = "us-texas-1", "demo"
	for _, fixture := range []struct{ id, shareType string }{
		{"first-store", "general"}, {"fast-store", "high-speed"}, {"last-store", "general"},
	} {
		created, err := client.CreateFileStore(t.Context(), region, project, k0rdent.FileStoreCreateRequest{
			Id: new(fixture.id), CapacityGiB: 512, ShareType: fixture.shareType,
		})
		if err != nil || created.Id != fixture.id {
			t.Fatalf("create returned %q, %v", created.Id, err)
		}
	}
	for _, test := range []struct {
		name   string
		params *k0rdent.ListFileStoresParams
		want   []string
	}{
		{"default cursor", nil, []string{"last-store", "fast-store", "first-store"}},
		{"filtered offsets", &k0rdent.ListFileStoresParams{Limit: new(int32(1)), ShareType: new("general")}, []string{"last-store", "first-store"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			queries = nil
			var ids []string
			for store, err := range client.AllFileStores(t.Context(), region, project, test.params) {
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, store.Id)
			}
			if !slices.Equal(ids, test.want) || len(queries) != 2 {
				t.Fatalf("file stores = %v, requests = %v", ids, queries)
			}
			if test.params == nil {
				if len(queries[0]) != 0 || queries[1].Get("pageToken") == "" || queries[1].Has("offset") {
					t.Fatalf("default listing did not use cursors: %v", queries)
				}
			} else if queries[0].Get("offset") != "0" || queries[1].Get("offset") != "1" ||
				queries[0].Get("shareType") != "general" || queries[1].Get("shareType") != "general" || test.params.Offset != nil {
				t.Fatalf("offset listing lost its position or filter: %v", queries)
			}
		})
	}
	page, err := client.ListFileStores(t.Context(), region, project, &k0rdent.ListFileStoresParams{
		Offset: new(int32(1)), Limit: new(int32(1)), IncludeTotal: new(false), ShareType: new("general"),
	})
	if err != nil || page.TotalCount != nil || page.FileStores == nil || len(*page.FileStores) != 1 || (*page.FileStores)[0].Id != "first-store" {
		t.Fatalf("single page without a total returned %+v, %v", page, err)
	}
	_, err = client.ListFileStores(t.Context(), region, project, &k0rdent.ListFileStoresParams{Offset: new(int32(0)), PageSize: new(1)})
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity || !apiErr.HasReason("INVALID_ARGUMENT") {
		t.Fatalf("mixed paging styles returned %v", err)
	}
}

func TestFileStorePagesUseTheRequestedPagingStyle(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		params      *k0rdent.ListFileStoresParams
		wantIDs     []string
	}{
		{"offset reply to cursor request", `{"fileStores":[{"id":"store"}],"offset":0,"limit":1}`, &k0rdent.ListFileStoresParams{PageSize: new(1)}, []string{"store"}},
		{"cursor reply to offset request", `{"fileStores":[{"id":"store"}],"nextPageToken":"again"}`, &k0rdent.ListFileStoresParams{IncludeTotal: new(false)}, nil},
		{"mixed reply", `{"fileStores":[{"id":"store"}],"totalCount":3,"nextPageToken":"again"}`, nil, []string{"store", "second"}},
		{"short cursor reply", `{"fileStores":[{"id":"store"}],"totalCount":3}`, &k0rdent.ListFileStoresParams{PageSize: new(3)}, []string{"store"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Query().Get("pageToken") == "again" {
					return sdkJSONReply(http.StatusOK, `{"fileStores":[{"id":"second"}],"offset":0,"limit":1,"totalCount":3}`), nil
				}
				if calls > 2 {
					t.Fatalf("unexpected request %s", req.URL)
				}
				reply := sdkJSONReply(http.StatusOK, test.reply)
				reply.Header.Set("X-Request-Id", "file-store-paging")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			checkError := func(err error) {
				t.Helper()
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.StatusCode != http.StatusOK || failure.Operation != "listFileStores" || failure.RequestID != "file-store-paging" {
					t.Fatalf("got %v, want the typed paging error with the request ID", err)
				}
			}
			page, err := client.ListFileStores(t.Context(), "region", "project", test.params)
			if test.wantIDs != nil {
				if err != nil || page.FileStores == nil || len(*page.FileStores) != 1 || (*page.FileStores)[0].Id != "store" {
					t.Fatalf("cursor page returned %+v, %v", page, err)
				}
				var ids []string
				for store, err := range client.AllFileStores(t.Context(), "region", "project", test.params) {
					if err != nil {
						t.Fatal(err)
					}
					ids = append(ids, store.Id)
				}
				if !slices.Equal(ids, test.wantIDs) || calls != len(test.wantIDs)+1 {
					t.Fatalf("%d requests yielded %v, want %v", calls, ids, test.wantIDs)
				}
				return
			}
			checkError(err)
			if page.FileStores != nil {
				t.Fatalf("failed page exposed rows: %+v", page)
			}
			entries := 0
			for store, err := range client.AllFileStores(t.Context(), "region", "project", test.params) {
				entries++
				checkError(err)
				if store.Id != "" {
					t.Fatalf("failed iterator exposed a store: %+v", store)
				}
			}
			if entries != 1 || calls != 2 {
				t.Fatalf("iterator yielded %d results after %d total requests", entries, calls)
			}
		})
	}
}

func TestFileStorePagesAcceptACompleteLegacyCursorReplyWithATotal(t *testing.T) {
	calls := 0
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return sdkJSONReply(http.StatusOK, `{"fileStores":[{"id":"store"}],"totalCount":1}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	params := &k0rdent.ListFileStoresParams{PageSize: new(3)}
	page, err := client.ListFileStores(t.Context(), "region", "project", params)
	if err != nil || page.TotalCount == nil || *page.TotalCount != 1 || page.FileStores == nil || len(*page.FileStores) != 1 {
		t.Fatalf("legacy page returned %+v, %v", page, err)
	}
	for _, paging := range []*k0rdent.ListFileStoresParams{nil, params} {
		var ids []string
		for row, err := range client.AllFileStores(t.Context(), "region", "project", paging) {
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, row.Id)
		}
		if !slices.Equal(ids, []string{"store"}) {
			t.Fatalf("legacy cursor returned %v", ids)
		}
	}
	if calls != 3 {
		t.Fatalf("legacy listing sent %d requests", calls)
	}
}

func TestFileStoreInterpretsGrantsAndExports(t *testing.T) {
	const body = `{"id":"export","consumers":[
		{"ref":"192.0.2.10"},{"ref":"workers","type":"instanceGroup","accessLevel":"future-access","mountPath":"/data"}
	],"exportLocations":[
		{"server":"192.0.2.30","path":"/data","preferred":true},
		{"server":"192.0.2.10","path":"/operator","preferred":true,"adminOnly":true},
		{"server":"192.0.2.30","path":"/archive"}
	]}`
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	store, err := client.GetFileStore(t.Context(), "us-texas-1", "demo", "export")
	if err != nil {
		t.Fatal(err)
	}
	grants := slices.Collect(store.ConsumerGrants())
	if len(grants) != 2 || grants[0].Ref != "192.0.2.10" || grants[0].Type != "ipAddress" || grants[0].AccessLevel != "rw" ||
		grants[1].Ref != "workers" || grants[1].Type != "instanceGroup" || grants[1].AccessLevel != "future-access" {
		t.Fatalf("grant defaults or explicit values were lost: %+v", grants)
	}
	if raw := (*store.Consumers)[0]; raw.Type != nil || raw.AccessLevel != nil {
		t.Fatal("reading the defaults changed the original grant")
	}
	locations, preferred := store.Exports()
	if len(locations) != 3 || locations[0].Path == nil || *locations[0].Path != "/operator" ||
		locations[1].Path == nil || *locations[1].Path != "/archive" || preferred == nil || preferred.Path == nil || *preferred.Path != "/data" {
		t.Fatalf("export order or preferred tenant location was lost: %+v, %+v", locations, preferred)
	}
	if raw := (*store.ExportLocations)[0]; raw.Path == nil || *raw.Path != "/data" {
		t.Fatal("sorting changed the original export order")
	}
	var empty sdk.FileStore
	if locations, preferred := empty.Exports(); len(locations) != 0 || preferred != nil || len(slices.Collect(empty.ConsumerGrants())) != 0 {
		t.Fatal("an empty store yielded grants or export locations")
	}
}

func TestFileStoreWaitReturnsTheSettledOrFailedObservation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		observations  []string
		wantCapacity  int64
		wantErrorText string
	}{
		{
			name: "active store is still reconciling",
			observations: []string{
				`{"id":"export","state":"active","capacityGiB":50,"reconciling":true}`,
				`{"id":"export","state":"active","capacityGiB":100,"reconciling":false}`,
			},
			wantCapacity: 100,
		},
		{
			name: "expansion fails while the store is active",
			observations: []string{
				`{"id":"export","state":"active","capacityGiB":50,"reconciling":true}`,
				`{"id":"export","state":"active","capacityGiB":50,"reconciling":true,"statusReason":"backend refused"}`,
			},
			wantCapacity:  50,
			wantErrorText: "latest change failed",
		},
		{
			name: "failed consumer ends reconciliation",
			observations: []string{
				`{"id":"export","state":"active","capacityGiB":50,"reconciling":true,"consumerStatus":[{"ref":"workers","state":"failed"}]}`,
			},
			wantCapacity:  50,
			wantErrorText: "consumer failed to reconcile",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export" {
					t.Fatalf("unexpected poll %s %s", req.Method, req.URL.Path)
				}
				if reads >= len(tc.observations) {
					t.Fatal("polled after reconciliation settled")
				}
				body := tc.observations[reads]
				reads++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			store, err := client.WaitForFileStore(t.Context(), "us-texas-1", "demo", "export", time.Millisecond)
			if tc.wantErrorText == "" && err != nil || tc.wantErrorText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrorText)) {
				t.Fatalf("wait error = %v, want %q", err, tc.wantErrorText)
			}
			if reads != len(tc.observations) || store.Id != "export" || store.CapacityGiB != tc.wantCapacity {
				t.Fatalf("wait returned %+v after %d reads", store, reads)
			}
		})
	}
}

func TestFileStoreDeletionWaitReportsFailedTeardown(t *testing.T) {
	reads := 0
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		reads++
		if reads > 1 {
			t.Fatal("polled after teardown failed")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"export","state":"deleting","statusReason":"backend refused"}`)),
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	err = client.WaitForFileStoreDeletion(t.Context(), "us-texas-1", "demo", "export", time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "file store teardown failed") || reads != 1 {
		t.Fatalf("deletion wait returned %v after %d reads", err, reads)
	}
}

func TestFileStoreWaitKeepsTheFirstObservedUID(t *testing.T) {
	const original = "00000000-0000-4000-8000-000000000001"
	const replacement = "00000000-0000-4000-8000-000000000002"
	for _, test := range []struct {
		name, finalIdentity string
		wantError           string
	}{
		{"same store", `,"uid":"` + original + `"`, ""},
		{"different store", `,"uid":"` + replacement + `"`, "response reports a different file store UID"},
		{"missing UID", "", "response did not confirm the file store UID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reads := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				reads++
				if reads == 1 {
					return sdkJSONReply(http.StatusOK, `{"id":"store","state":"creating"}`), nil
				}
				if reads == 2 {
					return sdkJSONReply(http.StatusOK, `{"id":"store","uid":"`+original+`","state":"creating"}`), nil
				}
				reply := sdkJSONReply(http.StatusOK, `{"id":"store","state":"active"`+test.finalIdentity+`}`)
				reply.Header.Set("X-Request-Id", "file-store-final-read")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			store, err := client.WaitForFileStore(t.Context(), "region", "demo", "store", time.Millisecond)
			if store.Uid == nil || store.Uid.String() != original || reads != 3 {
				t.Fatalf("wait returned UID %v after %d reads, error %v", store.Uid, reads, err)
			}
			if test.wantError == "" {
				if err != nil || store.State == nil || *store.State != k0rdent.FileStoreStateActive {
					t.Fatalf("same store did not settle: state %v, error %v", store.State, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.RequestID != "file-store-final-read" || failure.Operation != "getFileStore" || failure.Message != test.wantError {
				t.Fatalf("wait returned error %v, want %q with the last request ID", err, test.wantError)
			}
		})
	}
}

func TestFileStoreReadsKeepNamedConsumerObservations(t *testing.T) {
	const resource = `{"id":"export","capacityGiB":4294967297,"operation":` + wideStageProgress + `,"consumers":[],"consumerStatus":[
		{"state":"active"},{"ref":"","state":"active"},
		{"ref":"workers","state":"creating"},
		{"ref":"workers","state":"active","resolvedAddresses":["192.0.2.3"]},
		{"ref":"old-workers","state":"deleting","resolvedAddresses":[]},
		{"ref":"future","state":"new-state","extra":"ignored"},
		{"ref":"failed-workers","state":"failed","stateReason":"GROUP_MEMBERSHIP_DRIFTED",
		 "stateMessage":"membership changed","statusReason":"group_membership_drifted"}]}`
	const list = "/v1/regions/us-texas-1/projects/demo/storage/file-stores"
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		var body string
		switch req.URL.Path {
		case list + "/export":
			body = resource
		case list:
			body = `{"fileStores":[` + resource + `],"offset":0,"limit":1,"totalCount":1}`
		default:
			t.Fatalf("unexpected read %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := client.GetFileStore(ctx, "us-texas-1", "demo", "export")
	if err != nil {
		t.Fatal(err)
	}
	checkFileStoreObservations(t, store)
	page, err := client.ListFileStores(ctx, "us-texas-1", "demo", nil)
	if err != nil || page.FileStores == nil || len(*page.FileStores) != 1 || page.TotalCount == nil || *page.TotalCount != 1 {
		t.Fatalf("list returned %+v, %v", page, err)
	}
	checkFileStoreObservations(t, (*page.FileStores)[0])
}

func TestFileStoreWritesRejectUntrustedReceipts(t *testing.T) {
	for _, tc := range []struct {
		operation, method, body, message string
		status                           int
	}{
		{"createFileStore", http.MethodPost, `{"id":"other"}`, "different file store", http.StatusCreated},
		{"createFileStore", http.MethodPost, `{"id":"store","selfLink":"/v1/regions/region/projects/other/storage/file-stores/store"}`, "different file store", http.StatusCreated},
		{"updateFileStore", http.MethodPatch, `{"id":"other"}`, "different file store", http.StatusOK},
		{"updateFileStore", http.MethodPatch, `{"selfLink":"/v1/regions/region/projects/project/storage/file-stores/other"}`, "different file store", http.StatusOK},
		{"updateFileStore", http.MethodPatch, `{"id":"store","selfLink":"/v1/regions/other/projects/project/storage/file-stores/store"}`, "different file store", http.StatusOK},
		{"updateFileStore", http.MethodPatch, "{", "", http.StatusServiceUnavailable},
		{"updateFileStore", http.MethodPatch, "null", "", http.StatusOK},
	} {
		t.Run(tc.operation+"/"+http.StatusText(tc.status)+"/"+tc.body, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != tc.method {
					t.Errorf("method = %s, want %s", req.Method, tc.method)
				}
				reply := sdkJSONReply(tc.status, tc.body)
				reply.Header.Set("X-Request-Id", "file-store-write")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var store sdk.FileStore
			if tc.method == http.MethodPost {
				store, err = client.CreateFileStore(t.Context(), "region", "project",
					k0rdent.FileStoreCreateRequest{Id: new("store"), ShareType: "fast", CapacityGiB: 10})
			} else {
				store, err = client.UpdateFileStore(t.Context(), "region", "project", "store",
					k0rdent.FileStoreUpdateRequest{CapacityGiB: new(int64(20))})
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.StatusCode != tc.status || failure.Operation != tc.operation ||
				failure.RequestID != "file-store-write" || !strings.Contains(failure.Message, tc.message) ||
				store.Id != "" || store.SelfLink != nil || calls != 1 {
				t.Fatalf("store=%+v, error=%v, calls=%d", store, err, calls)
			}
		})
	}
}

func TestFileStoreReadsRejectConflictingScope(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantList   bool
	}{
		{name: "different ID", body: `{"id":"other"}`},
		{name: "different ID in the only reported identity", body: `{"selfLink":"/v1/regions/region/projects/project/storage/file-stores/other"}`},
		{name: "same ID with a self link naming another store", body: `{"id":"export","selfLink":"/v1/regions/region/projects/project/storage/file-stores/other"}`},
		{name: "different project", body: `{"id":"export","selfLink":"/v1/regions/region/projects/other/storage/file-stores/export"}`},
		{name: "different list ID in self link", body: `{"fileStores":[{"id":"export","selfLink":"/v1/regions/region/projects/project/storage/file-stores/other"}]}`, wantList: true},
		{name: "different list region", body: `{"fileStores":[{"id":"local"},{"id":"export","selfLink":"/v1/regions/other/projects/project/storage/file-stores/export"}],"nextPageToken":"more"}`, wantList: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				answer := sdkJSONReply(http.StatusOK, tc.body)
				answer.Header.Set("X-Request-Id", "store-scope")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantList {
				page, err := client.ListFileStores(t.Context(), "region", "project", nil)
				assertFileStoreScopeError(t, err, "listFileStores")
				if page.FileStores != nil || page.NextPageToken != nil {
					t.Fatalf("list returned part of a rejected page: %+v", page)
				}
				return
			}
			store, err := client.GetFileStore(t.Context(), "region", "project", "export")
			assertFileStoreScopeError(t, err, "getFileStore")
			if store.Id != "" || store.SelfLink != nil {
				t.Fatalf("read returned the rejected store: %+v", store)
			}
		})
	}
}

func assertFileStoreScopeError(t *testing.T, err error, operation string) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusOK || failure.Operation != operation || failure.RequestID != "store-scope" {
		t.Fatalf("%s returned %v", operation, err)
	}
}

func TestFileStoreUngrantableGroupsUsesLatestConfiguredStatus(t *testing.T) {
	failed := new(k0rdent.FileStoreConsumerStatusStateFailed)
	refused := new(k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE)
	statuses := filestore.ConsumerStatuses{
		{Ref: new("z"), State: failed, StateReason: refused},
		{Ref: new("removed"), State: failed, StateReason: refused},
		{Ref: new("recovered"), State: failed, StateReason: refused},
		{Ref: new("a"), State: failed, StateReason: refused},
		{Ref: new("recovered"), State: new(k0rdent.FileStoreConsumerStatusStateActive), StateReason: refused},
		{Ref: new("unknown"), StateReason: refused},
		{Ref: new("drifted"), State: failed, StateReason: new(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED)},
		{Ref: new("legacy"), State: failed, StatusReason: new("group_no_longer_grantable")},
		{Ref: new("classified"), State: failed, StatusReason: new("group_no_longer_grantable (ref: code)")},
		{Ref: new("current"), State: failed, StateReason: new(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED), StatusReason: new("group_no_longer_grantable")},
	}
	got := statuses.UngrantableGroups([]string{"z", "a", "recovered", "unknown", "drifted", "legacy", "classified", "current", "z"})
	if !slices.Equal(got, []string{"a", "legacy", "z"}) {
		t.Fatalf("ungrantable groups = %v, want [a legacy z]", got)
	}
}

func checkFileStoreObservations(t *testing.T, store sdk.FileStore) {
	t.Helper()
	if store.Id != "export" || store.CapacityGiB != 4294967297 || store.Consumers == nil || len(*store.Consumers) != 0 {
		t.Fatalf("store = %+v", store)
	}
	checkWideLifecycleProgress(t, store.Operation)
	observed := store.ConsumerStatus.ByRef()
	if len(observed) != 4 {
		t.Fatalf("observations = %+v", observed)
	}
	workers := observed["workers"]
	if workers.State == nil || *workers.State != k0rdent.FileStoreConsumerStatusStateActive ||
		workers.ResolvedAddresses == nil || len(*workers.ResolvedAddresses) != 1 || (*workers.ResolvedAddresses)[0] != "192.0.2.3" {
		t.Fatalf("workers status = %+v", workers)
	}
	old := observed["old-workers"]
	if old.State == nil || *old.State != k0rdent.FileStoreConsumerStatusStateDeleting || old.ResolvedAddresses == nil || len(*old.ResolvedAddresses) != 0 {
		t.Fatalf("old workers' status = %+v", old)
	}
	future := observed["future"]
	if future.State == nil || *future.State != "new-state" || future.ResolvedAddresses != nil {
		t.Fatalf("future status = %+v", future)
	}
	failed := observed["failed-workers"]
	if failed.StateReason == nil || *failed.StateReason != k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED ||
		failed.StateMessage == nil || *failed.StateMessage != "membership changed" || failed.StatusReason == nil || *failed.StatusReason != "group_membership_drifted" {
		t.Fatalf("failed workers' status = %+v", failed)
	}
}
