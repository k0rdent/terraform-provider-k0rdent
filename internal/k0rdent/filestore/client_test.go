package filestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

func TestConsumerRequestsPreserveTheGrantPayload(t *testing.T) {
	var omitted filestore.ConsumerRequests
	configured := filestore.ConsumerRequests{
		{Ref: "192.0.2.10"},
		{
			Ref:         "compute",
			Type:        new(k0rdent.ConsumerTypeInstanceGroup),
			AccessLevel: new(k0rdent.ConsumerAccessLevelRw),
			MountPath:   new("/mnt/store"),
			Network:     &filestore.ConsumerNetwork{Type: k0rdent.ConsumerNetworkTypeEthernet, MACAddress: new("02:00:00:00:00:00")},
		},
		{
			Ref:     "compute-ib",
			Type:    new(k0rdent.ConsumerTypeInstanceGroup),
			Network: &filestore.ConsumerNetwork{Type: k0rdent.ConsumerNetworkTypeInfiniband, GUID: new("0x0000000000000001")},
		},
	}
	for _, test := range []struct {
		name      string
		consumers *[]k0rdent.Consumer
		want      string
	}{
		{"omit", omitted.Optional(), `{}`},
		{"explicit empty", (filestore.ConsumerRequests{}).Optional(), `{"consumers":[]}`},
		{"clear", omitted.Replacement(), `{"consumers":[]}`},
		{"replace", configured.Replacement(), `{"consumers":[{"ref":"192.0.2.10"},` +
			`{"accessLevel":"rw","mountPath":"/mnt/store","network":{"macAddress":"02:00:00:00:00:00","type":"ethernet"},"ref":"compute","type":"instanceGroup"},` +
			`{"network":{"guid":"0x0000000000000001","type":"infiniband"},"ref":"compute-ib","type":"instanceGroup"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := json.Marshal(k0rdent.FileStoreUpdateRequest{Consumers: test.consumers})
			if err != nil || string(got) != test.want {
				t.Fatalf("update = %s, %v; want %s", got, err, test.want)
			}
		})
	}
}

func TestFileStoreItemsHonorsExplicitPageBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		budget, pages int
	}{
		{name: "above shared default", budget: 1001, pages: 1001},
		{name: "maximum int", budget: math.MaxInt, pages: 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rows := filestore.Items(t.Context(), nil, tc.budget, func(_ context.Context, _ *k0rdent.ListFileStoresParams) (filestore.Page, error) {
				calls++
				next := fmt.Sprintf("cursor-%d", calls)
				if calls == tc.pages {
					next = ""
				}
				var page filestore.Page
				err := json.Unmarshal([]byte(fmt.Sprintf(`{"fileStores":[],"nextPageToken":%q}`, next)), &page)
				return page, err
			})
			var failure error
			for _, err := range rows {
				if err != nil {
					failure = err
				}
			}
			if failure != nil || calls != tc.pages {
				t.Fatalf("valid %d-page walk fetched %d pages and returned %v", tc.pages, calls, failure)
			}
		})
	}
}

func TestStoreWatchKeepsTheUIDAcrossUnconfirmedReads(t *testing.T) {
	const first = `,"uid":"00000000-0000-4000-8000-000000000001"`
	const replacement = `,"uid":"00000000-0000-4000-8000-000000000002"`
	steps := []struct{ identity, message string }{
		{"", ""},
		{first, ""},
		{replacement, "response reports a different file store UID"},
		{"", "response did not confirm the file store UID"},
		{first, ""},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(steps) || req.Method != http.MethodGet ||
			req.URL.Path != "/v1/regions/region/projects/project/storage/file-stores/store" {
			t.Errorf("unexpected read %d: %s %s", i, req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "store-read")
		_, _ = fmt.Fprintf(w, `{"id":"store"%s}`, steps[i].identity)
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	watch := (filestore.Client{Wire: wire}).WatchFileStore("region", "project", "store", "")
	for i, step := range steps {
		store, answer, err := watch.Read(t.Context())
		if step.message == "" {
			if err != nil || store == nil || store.Id != "store" || answer.HTTP == nil {
				t.Fatalf("read %d = %+v, %v", i, store, err)
			}
			continue
		}
		var failure *k0rdent.APIError
		if !errors.As(err, &failure) || failure.Message != step.message || failure.RequestID != "store-read" ||
			failure.Operation != "getFileStore" || failure.StatusCode != http.StatusOK || store != nil || answer.HTTP != nil ||
			!errors.Is(watch.IdentityError(), err) {
			t.Fatalf("read %d = %+v, %v, want %q with read metadata", i, store, err, step.message)
		}
	}
	if n := int(calls.Load()); n != len(steps) {
		t.Fatalf("sent %d requests, want %d", n, len(steps))
	}
}
