package sdk_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestRuntimeEventTailKeepsMatchingEventsWithinItsReadBudget(t *testing.T) {
	const first = `{"events":[{"level":"warn","message":"first"},{"level":"info"},{"level":"error","message":"second"}],"cursor":"next"}`
	for _, tc := range []struct {
		name, second string
		more         bool
		fail         bool
	}{
		{name: "short page", second: `{"events":[{"level":"warn","message":"third"}],"cursor":"resume"}`},
		{name: "page limit", second: `{"events":[{"level":"warn","message":"third"},{"level":"info"},{}],"cursor":"resume"}`, more: true},
		{name: "cycle", second: `{"events":[{"level":"warn","message":"third"}],"cursor":"next"}`, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cursors []string
			wire, err := k0rdent.NewClient("https://example.test", k0rdent.WithHTTPClient(&http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				cursors = append(cursors, query.Get("after"))
				if query.Get("limit") != "3" || req.Header.Get("X-Test-Events") != "tail" {
					t.Fatalf("event request lost its limit or editor: %s %v", req.URL, req.Header)
				}
				body := tc.second
				if len(cursors) == 1 {
					body = first
				}
				return sdkJSONReply(http.StatusOK, body), nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			reader := cluster.RuntimeEventReader{Wire: wire}
			params := k0rdent.ListClusterRuntimeEventsParams{After: new("start"), Limit: new(int32(3)), Level: &[]string{"warn", "error"}}
			limits := cluster.RuntimeEventTailLimits{Pages: 2, Keep: 2}
			tail, err := reader.Tail(t.Context(), "test", "demo", "cluster", params, limits, func(_ context.Context, req *http.Request) error {
				req.Header.Set("X-Test-Events", "tail")
				return nil
			})
			if !slices.Equal(cursors, []string{"start", "next"}) || *params.After != "start" {
				t.Fatalf("request cursors = %v, starting cursor = %q", cursors, *params.After)
			}
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "repeated a continuation cursor") || len(tail.Events) != 0 || tail.Matched != 0 {
					t.Fatalf("tail = %+v, error = %v", tail, err)
				}
				return
			}
			if err != nil || tail.Matched != 3 || len(tail.Events) != 2 || tail.MayHaveMore != tc.more {
				t.Fatalf("tail = %+v, error = %v", tail, err)
			}
			if tail.Events[0].Message == nil || *tail.Events[0].Message != "second" || tail.Events[1].Message == nil || *tail.Events[1].Message != "third" {
				t.Fatalf("events = %+v, want second and third in service order", tail.Events)
			}
		})
	}
}

func TestAllClusterRuntimeEventsRejectsACursorCycle(t *testing.T) {
	const resume = "start/+="
	var cursors []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		cursors = append(cursors, query.Get("after"))
		if query.Get("operation") != "execution-1" || query.Get("limit") != "5" || req.Header.Get("X-Test-Scope") != "event-log" {
			t.Fatalf("event request lost its options: %s %v", req.URL, req.Header)
		}
		return sdkJSONReply(http.StatusOK, `{"events":[{"message":"first"}],"cursor":"next"}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	params := &k0rdent.ListClusterRuntimeEventsParams{After: new(resume), Limit: new(int32(5)), Operation: new("execution-1")}
	var messages []string
	var failures []error
	for event, err := range client.AllClusterRuntimeEvents(t.Context(), "test", "demo", "cluster", params, func(_ context.Context, req *http.Request) error {
		req.Header.Set("X-Test-Scope", "event-log")
		return nil
	}) {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if event.Message == nil {
			t.Fatalf("event has no message: %+v", event)
		}
		messages = append(messages, *event.Message)
	}
	if !slices.Equal(cursors, []string{resume, "next"}) || *params.After != resume || !slices.Equal(messages, []string{"first"}) ||
		len(failures) != 1 || !strings.Contains(failures[0].Error(), "repeated a continuation cursor") {
		t.Fatalf("request cursors = %v, starting cursor = %q, messages = %v, errors = %v", cursors, *params.After, messages, failures)
	}
}

func TestSDKRuntimeEventHistoryAgainstTheFakeContract(t *testing.T) {
	const region, project, cluster = "us-texas-1", "demo", "event-history"
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	request := sdk.NewClusterCreateRequest("/v1/regions/us-texas-1/compute/cluster-types/cpu-general")
	request.Id = new(cluster)
	if _, err := client.CreateCluster(ctx, region, project, request); err != nil {
		t.Fatal(err)
	}
	created, err := client.ListClusterRuntimeEvents(ctx, region, project, cluster, nil)
	if err != nil || len(created.Events) == 0 || created.Cursor == nil || created.Events[0].Operation == nil {
		t.Fatalf("create events = %+v, error = %v", created, err)
	}
	createID := *created.Events[0].Operation
	if _, err := client.WaitForCluster(ctx, region, project, cluster, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteCluster(ctx, region, project, cluster); err != nil {
		t.Fatal(err)
	}
	current, err := client.ListClusterRuntimeEvents(ctx, region, project, cluster, nil)
	if err != nil || len(current.Events) == 0 || current.Events[0].Operation == nil || *current.Events[0].Operation == createID {
		t.Fatalf("latest operation events = %+v, error = %v", current, err)
	}
	deleteID := *current.Events[0].Operation

	var history []string
	params := &k0rdent.ListClusterRuntimeEventsParams{Limit: new(int32(1)), Operation: new("all")}
	for event, err := range client.AllClusterRuntimeEvents(ctx, region, project, cluster, params) {
		if err != nil || event.Operation == nil {
			t.Fatalf("history event = %+v, error = %v", event, err)
		}
		history = append(history, *event.Operation)
	}
	if len(history) != len(created.Events)+len(current.Events) {
		t.Fatalf("history = %v, want %d create events and %d delete events", history, len(created.Events), len(current.Events))
	}
	for index, got := range history {
		want := createID
		if index >= len(created.Events) {
			want = deleteID
		}
		if got != want {
			t.Fatalf("history event %d operation = %q, want %q", index, got, want)
		}
	}

	params.Operation = &createID
	params.Stage = new(k0rdent.ListClusterRuntimeEventsParamsStage(k0rdent.ClusterRuntimeEventStageReservingHardware))
	filtered, err := client.ListClusterRuntimeEvents(ctx, region, project, cluster, params)
	if err != nil || len(filtered.Events) != 1 || filtered.Events[0].OccurredAt == nil || filtered.Events[0].Stage == nil ||
		*filtered.Events[0].Stage != k0rdent.ClusterRuntimeEventStageReservingHardware {
		t.Fatalf("stage-filtered create events = %+v, error = %v", filtered, err)
	}
	params.Since = filtered.Events[0].OccurredAt
	inclusive, err := client.ListClusterRuntimeEvents(ctx, region, project, cluster, params)
	if err != nil || len(inclusive.Events) != 1 {
		t.Fatalf("events at the since boundary = %+v, error = %v", inclusive, err)
	}
	params.Since = new(params.Since.Add(time.Second))
	empty, err := client.ListClusterRuntimeEvents(ctx, region, project, cluster, params)
	if err != nil || empty.Events == nil || len(empty.Events) != 0 || empty.Cursor != nil {
		t.Fatalf("events after the since boundary = %+v, error = %v", empty, err)
	}

	for _, displayName := range []string{"fake-creates-slowly", "fake-never-settles"} {
		request.Id = &displayName
		request.DisplayName = &displayName
		if _, err := client.CreateCluster(ctx, region, project, request); err != nil {
			t.Fatal(err)
		}
		if page, err := client.ListClusterRuntimeEvents(ctx, region, project, displayName, nil); err != nil || len(page.Events) == 0 {
			t.Fatalf("%s events = %+v, error = %v", displayName, page, err)
		}
	}
}
