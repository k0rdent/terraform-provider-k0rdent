package vpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

func TestDefaultGroupLookupHonorsMaxIntPageBudget(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"securityGroups":[{"id":"group-%d"}],"offset":%d,"limit":1,"totalCount":1200}`, n, n-1)
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	uid := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	found, err := (vpc.DefaultGroupReader{Wire: wire}).Find(t.Context(), "west", "example", &uid, new(1), math.MaxInt)
	if err != nil || found || requests.Load() != 1200 {
		t.Fatalf("lookup = %v with error %v after %d pages, want false without an error after 1200 pages", found, err, requests.Load())
	}
}

func TestDefaultGroupLookupRefusesIncompleteCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Query().Get("offset") {
		case "0":
			_, _ = fmt.Fprint(w, `{"securityGroups":[{"id":"unrelated"}],"offset":0,"limit":1,"totalCount":2}`)
		case "1":
			_, _ = fmt.Fprint(w, `{"securityGroups":[],"offset":1,"limit":1}`)
		default:
			t.Errorf("unexpected page query: %s", req.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	uid := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	found, err := (vpc.DefaultGroupReader{Wire: wire}).Find(t.Context(), "west", "example", &uid, new(1), 2)
	var failure *k0rdent.APIError
	if found || !errors.As(err, &failure) || failure.Operation != "listSecurityGroups" || failure.StatusCode != 0 {
		t.Fatalf("lookup = %v, %v, want a listSecurityGroups request error", found, err)
	}
	if cause := errors.Unwrap(failure); cause == nil || cause.Error() != "empty page before the reported total" {
		t.Fatalf("request error cause = %v, want an incomplete catalog error", cause)
	}
}

func TestBindingWatchFindsTheDefaultGroupForItsObservedVPC(t *testing.T) {
	const scope = "/v1/regions/west/projects/example/networking"
	const owned = "00000000-0000-4000-8000-000000000001"
	const unrelated = "00000000-0000-4000-8000-000000000002"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case scope + "/vpcs/fabric":
			_, _ = fmt.Fprintf(w, `{"id":"fabric","uid":%q}`, owned)
		case scope + "/security-groups":
			if req.URL.Query().Get("limit") != "2" || req.URL.Query().Get("offset") != "0" {
				t.Errorf("unexpected page query: %s", req.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(w, `{"securityGroups":[{"id":"unrelated","ownerKind":"vpc","ownerId":%q},`+
				`{"id":"default","ownerKind":"vpc","ownerId":%q}],"totalCount":2}`, unrelated, owned)
		default:
			t.Errorf("unexpected path: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	watch := (vpc.BindingClient{Wire: wire}).WatchBinding("west", "example", "fabric", nil)
	if found, err := watch.HasDefaultGroup(t.Context(), 2, 1); err == nil || found || requests.Load() != 0 {
		t.Fatalf("lookup without a UID = %v, %v; requests = %d", found, err, requests.Load())
	}
	if _, _, err := watch.Read(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if found, err := watch.HasDefaultGroup(t.Context(), 2, 1); err != nil || !found || requests.Load() != 2 {
		t.Fatalf("lookup with an observed UID = %v, %v; requests = %d", found, err, requests.Load())
	}
}

func TestBindingWatchConfirmsTheUIDFromAnAcceptedReceiptWithoutGroups(t *testing.T) {
	const original = "00000000-0000-4000-8000-000000000001"
	const replacement = "00000000-0000-4000-8000-000000000002"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/regions/region/projects/project/networking/vpcs/fabric" {
			t.Errorf("unexpected request path %q", req.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			if req.Method != http.MethodPost {
				t.Errorf("binding write used %s", req.Method)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"id":"fabric","uid":"`+original+`"}`)
			return
		}
		if req.Method != http.MethodGet {
			t.Errorf("readback used %s", req.Method)
		}
		w.Header().Set("X-Request-Id", "binding-readback")
		uid := original
		if calls.Load() == 2 {
			uid = replacement
		}
		_, _ = fmt.Fprintf(w, `{"id":"fabric","uid":%q,"securityGroups":["desired"]}`, uid)
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	watch := (vpc.BindingClient{Wire: wire}).WatchBinding("region", "project", "fabric", nil)
	write, _, err := watch.SetVPCSecurityGroups(t.Context(), []string{"desired"})
	if err == nil || !write.Accepted || watch.UID() == nil || watch.UID().String() != original {
		t.Fatalf("receipt = %+v, error = %v, watched UID = %v", write, err, watch.UID())
	}
	*write.UID = uuid.MustParse(replacement)
	err = watch.Confirm(t.Context())
	var failure *k0rdent.APIError
	if !errors.As(err, &failure) || failure.Message != "response reports a different VPC UID" ||
		failure.Operation != "getVPC" || failure.StatusCode != http.StatusOK || failure.RequestID != "binding-readback" {
		t.Fatalf("replacement read = %v", err)
	}
	if err := watch.Confirm(t.Context()); err != nil {
		t.Fatalf("original read = %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("sent %d requests, want 3", n)
	}
}

func TestBindingWatchDoesNotShareItsUIDWithTheCaller(t *testing.T) {
	original := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	replacement := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	expected := original
	watch := (vpc.BindingClient{}).WatchBinding("region", "project", "fabric", &expected)
	expected = replacement
	if got := watch.UID(); got == nil || *got != original {
		t.Fatalf("mutating the input changed the watched UID to %v", got)
	}
	*watch.UID() = replacement
	if got := watch.UID(); got == nil || *got != original {
		t.Fatalf("mutating the returned UID changed the watched UID to %v", got)
	}
}

func TestOwnedVPCCatalogSelectsTheFirstIDAfterAChangingWalk(t *testing.T) {
	const owner = "owner-id"
	limits := vpc.CatalogLimits{PageSize: 1, MaxPages: 2, Attempts: 2}
	for _, kind := range []k0rdent.VPCOwnerKind{k0rdent.VPCOwnerKindCluster, k0rdent.VPCOwnerKindInstanceGroup} {
		t.Run(string(kind), func(t *testing.T) {
			keys := []string{"west", "east", "west", "east"}
			totals := []int64{3, 2, 2, 2}
			calls := 0
			catalog := vpc.CatalogReader(func(_ context.Context, query *k0rdent.ListVPCsParams) (k0rdent.VPCPage, error) {
				if calls >= len(keys) {
					t.Fatal("received an extra catalog request")
				}
				wantOffset := int32(calls % 2)
				if query.Offset == nil || *query.Offset != wantOffset || query.Limit == nil || *query.Limit != 1 {
					t.Fatalf("catalog request %d did not ask for offset %d and limit 1", calls+1, wantOffset)
				}
				filter, other := query.ClusterId, query.InstanceGroupId
				if kind == k0rdent.VPCOwnerKindInstanceGroup {
					filter, other = other, filter
				}
				if filter == nil || *filter != owner || other != nil {
					t.Fatalf("catalog request %d did not scope its %s owner filter", calls+1, kind)
				}
				page := k0rdent.VPCPage{Vpcs: []k0rdent.VPC{{Id: keys[calls]}}, TotalCount: &totals[calls]}
				calls++
				return page, nil
			})
			got, stable, err := catalog.FirstOwnedVPC(t.Context(), kind, owner, limits)
			if err != nil || !stable || got == nil || *got != "east" || calls != len(keys) {
				t.Fatalf("catalog selected %v, stable = %v, error = %v, page requests = %d", got, stable, err, calls)
			}
		})
	}
}

func TestBindingCatalogListsNamedVPCsThatAreStillPresent(t *testing.T) {
	rows := []k0rdent.VPC{
		{Id: "active", DisplayName: new("Fabric"), State: new(k0rdent.VPCStateActive)},
		{Id: "deleting", State: new(k0rdent.VPCStateDeleting)},
		{Id: "deleted", State: new(k0rdent.VPCState("deleted"))},
		{Id: "failed", State: new(k0rdent.VPCStateFailed)},
		{Id: "unreported"},
		{State: new(k0rdent.VPCStateActive)},
	}
	limits := vpc.CatalogLimits{PageSize: 3, MaxPages: 2, Attempts: 1}
	for _, listErr := range []error{nil, errors.New("second page unavailable")} {
		catalog := vpc.CatalogReader(func(_ context.Context, query *k0rdent.ListVPCsParams) (k0rdent.VPCPage, error) {
			begin := int(*query.Offset)
			end := begin + int(*query.Limit)
			if begin != 0 && listErr != nil {
				return k0rdent.VPCPage{}, listErr
			}
			return k0rdent.VPCPage{Vpcs: rows[begin:end], TotalCount: new(int64(len(rows)))}, nil
		})
		entries, stable, err := catalog.BindingEntries(t.Context(), limits)
		ids, idsStable, idsErr := catalog.BindingIDs(t.Context(), limits)
		if listErr != nil {
			if !errors.Is(idsErr, listErr) || idsStable || ids != nil {
				t.Fatalf("partial catalog returned IDs %v, stable = %v, error = %v", ids, idsStable, idsErr)
			}
			if !errors.Is(err, listErr) || stable || entries != nil {
				t.Fatalf("partial catalog returned entries %v, stable %v, error %v", entries, stable, err)
			}
			continue
		}
		if err != nil || !stable || len(entries) != 3 {
			t.Fatalf("catalog returned entries %v, stable %v, error %v", entries, stable, err)
		}
		if idsErr != nil || !idsStable || !slices.Equal(ids, []string{"active", "failed", "unreported"}) {
			t.Fatalf("catalog returned IDs %v, stable = %v, error = %v", ids, idsStable, idsErr)
		}
		if entries[0].VPC != "active" || entries[0].DisplayName == nil || *entries[0].DisplayName != "Fabric" ||
			entries[1].VPC != "failed" || entries[1].DisplayName != nil || entries[2].VPC != "unreported" {
			t.Fatalf("unexpected binding entries: %+v", entries)
		}
	}
}

func TestBindingSnapshotKeepsAttachedAndConfiguredGroupsDistinct(t *testing.T) {
	const scope = "/v1/regions/west/projects/example/networking"
	uid := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	vpcs := map[string][]string{
		"fabric":      {"default"},
		"empty":       {},
		"unconfirmed": {"unavailable"},
	}
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case scope + "/vpcs/fabric", scope + "/vpcs/empty", scope + "/vpcs/unconfirmed":
			w.Header().Set("X-Request-Id", "vpc-read")
			id := path.Base(r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "uid": uid, "state": "active", "securityGroups": vpcs[id],
			})
		case scope + "/security-groups/default":
			lookups.Add(1)
			_, _ = fmt.Fprintf(w, `{"id":"default","ownerKind":"vpc","ownerId":%q}`, uid.String())
		case scope + "/security-groups/unavailable":
			lookups.Add(1)
			w.Header().Set("X-Request-Id", "ownership-read")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected ownership read: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	client := vpc.BindingClient{Wire: wire}
	for _, tc := range []struct {
		name       string
		id         string
		mode       vpc.BindingMode
		attached   []string
		configured []string
		lookups    int32
		wantError  bool
	}{
		{name: "configured default group by ID", id: "fabric", mode: vpc.BindingExplicit, attached: []string{"default"}, configured: []string{"default"}},
		{name: "configured platform default", id: "fabric", mode: vpc.BindingDefault, attached: []string{"default"}, configured: []string{}, lookups: 1},
		{name: "imported platform default", id: "fabric", mode: vpc.BindingInfer, attached: []string{"default"}, configured: []string{}, lookups: 1},
		{name: "imported empty binding", id: "empty", mode: vpc.BindingInfer, attached: []string{}, configured: []string{}},
		{name: "default lookup failed", id: "unconfirmed", mode: vpc.BindingDefault, attached: []string{"unavailable"}, configured: []string{"unavailable"}, lookups: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := lookups.Load()
			watch := client.WatchBinding("west", "example", tc.id, &uid)
			snapshot, answer, err := watch.SnapshotReader(tc.mode)(t.Context())
			if err != nil || snapshot == nil || answer.HTTP == nil || k0rdent.RequestIDFromHeader(answer.HTTP.Header) != "vpc-read" {
				t.Fatalf("VPC read lost snapshot or metadata: %+v, %v", snapshot, err)
			}
			if (snapshot.DefaultLookupError != nil) != tc.wantError || lookups.Load()-before != tc.lookups {
				t.Fatalf("ownership reads = %d, error = %v", lookups.Load()-before, snapshot.DefaultLookupError)
			}
			if tc.wantError {
				var failure *k0rdent.APIError
				if !errors.As(snapshot.DefaultLookupError, &failure) || failure.RequestID != "ownership-read" {
					t.Fatalf("ownership read lost its request ID: %v", snapshot.DefaultLookupError)
				}
			}
			if !slices.Equal(snapshot.Attached, tc.attached) || !slices.Equal(snapshot.Configured, tc.configured) || snapshot.Configured == nil {
				t.Fatalf("attached = %v and configured = %v, want %v and %v", snapshot.Attached, snapshot.Configured, tc.attached, tc.configured)
			}
			if snapshot.UID == nil || *snapshot.UID != uid || snapshot.State == nil || *snapshot.State != k0rdent.VPCStateActive {
				t.Fatalf("snapshot lost identity or state: %+v", snapshot)
			}
		})
	}
	before := lookups.Load()
	replaced := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	watch := client.WatchBinding("west", "example", "fabric", &replaced)
	got, _, err := watch.SnapshotReader(vpc.BindingDefault)(t.Context())
	var refusal *k0rdent.APIError
	if got != nil || !errors.As(err, &refusal) || refusal.RequestID != "vpc-read" || lookups.Load() != before {
		t.Fatalf("unconfirmed identity returned a snapshot or ran the ownership lookup: %+v, %v", got, err)
	}
}

func TestBindingLifecycleReaderChecksTrackedIdentity(t *testing.T) {
	const original = "00000000-0000-4000-8000-000000000001"
	const replacement = "00000000-0000-4000-8000-000000000002"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/west/projects/example/networking/vpcs/fabric" {
			t.Errorf("unexpected VPC path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "rendering")
		uid := original
		if calls.Add(1) == 3 {
			uid = replacement
		}
		_, _ = fmt.Fprintf(w, `{"id":"fabric","uid":%q,"state":"creating"}`, uid)
	}))
	defer server.Close()
	wire, err := k0rdent.NewClient(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	watch := (vpc.BindingClient{Wire: wire}).WatchBinding("west", "example", "fabric", new(uuid.MustParse(original)))
	state, reported, reply, err := watch.LifecycleReader(false)(t.Context())
	if err != nil || !reported || state != "creating" || reply.HTTP == nil || k0rdent.RequestIDFromHeader(reply.HTTP.Header) != "rendering" {
		t.Fatalf("first lifecycle read reported %q, %v with error %v", state, reported, err)
	}
	for _, reject := range []struct {
		requireGroups bool
		message       string
	}{
		{requireGroups: true, message: "response is missing required array securityGroups"},
		{message: "response reports a different VPC UID"},
	} {
		state, reported, _, err = watch.LifecycleReader(reject.requireGroups)(t.Context())
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if reported || state != "" || !ok || failure.Message != reject.message || failure.RequestID != "rendering" {
			t.Fatalf("rejected read reported %q, %v with error %v", state, reported, err)
		}
	}
}
