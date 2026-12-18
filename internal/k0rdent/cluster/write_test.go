package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func TestClusterWritesDecodeFullWidthReceipts(t *testing.T) {
	const region, project, id = "region", "project", "example"
	const observation = `{"id":"example","nodeCount":4294967297,"nodePools":[],"operation":{"executionId":"execution","status":"running"}}`
	create := func(ctx context.Context, client cluster.Client) (behavior.Result[cluster.Observation], error) {
		return client.CreateCluster(ctx, region, project, k0rdent.ClusterCreateRequest{ClusterType: "template"})
	}
	scaleBody := clusterScaleRequest(t)
	scale := func(ctx context.Context, client cluster.Client) (behavior.Result[cluster.Observation], error) {
		return client.ScaleCluster(ctx, region, project, id, scaleBody)
	}
	update := func(ctx context.Context, client cluster.Client) (behavior.Result[cluster.Observation], error) {
		return client.UpdateCluster(ctx, region, project, id, k0rdent.ClusterUpdateRequest{Description: new("updated")})
	}
	upgrade := func(ctx context.Context, client cluster.Client) (behavior.Result[cluster.Observation], error) {
		return client.UpgradeCluster(ctx, region, project, id, k0rdent.UpgradeClusterRequest{})
	}
	cancel := func(ctx context.Context, client cluster.Client) (behavior.Result[cluster.Observation], error) {
		return client.CancelCluster(ctx, region, project, id, k0rdent.CancelClusterRequest{ExecutionId: "target-execution"})
	}
	for _, tc := range []struct {
		name, method, suffix string
		status               int
		call                 func(context.Context, cluster.Client) (behavior.Result[cluster.Observation], error)
	}{
		{"create", http.MethodPost, "/clusters", http.StatusCreated, create},
		{"scale", http.MethodPost, "/clusters/example/scale", http.StatusOK, scale},
		{"update", http.MethodPatch, "/clusters/example", http.StatusOK, update},
		{"queued update", http.MethodPatch, "/clusters/example", http.StatusAccepted, update},
		{"upgrade", http.MethodPost, "/clusters/example/upgrade", http.StatusOK, upgrade},
		{"cancel", http.MethodPost, "/clusters/example/cancel", http.StatusAccepted, cancel},
		{"already cancelled", http.MethodPost, "/clusters/example/cancel", http.StatusOK, cancel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != tc.method || !strings.HasSuffix(req.URL.Path, tc.suffix) {
					http.Error(w, "unexpected operation", http.StatusBadRequest)
					return
				}
				if strings.HasSuffix(tc.suffix, "/cancel") {
					var body k0rdent.CancelClusterRequest
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ExecutionId != "target-execution" {
						http.Error(w, "cancel must name the execution", http.StatusBadRequest)
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, observation)
			}))
			t.Cleanup(server.Close)
			receipt, err := tc.call(t.Context(), clusterWriteClient(t, server.URL))
			if err != nil || !receipt.Decoded() || receipt.Answer.HTTP.StatusCode != tc.status {
				t.Fatalf("receipt = %+v, error = %v", receipt, err)
			}
			got := receipt.Value
			if got.Id != id || got.NodeCount == nil || *got.NodeCount != 4294967297 ||
				got.Operation == nil || got.Operation.ExecutionId == nil || *got.Operation.ExecutionId != "execution" {
				t.Fatalf("cluster = %+v", got)
			}
		})
	}
}

func TestClusterWriteFailureKeepsHTTPAnswerWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"malformed success", http.StatusOK, `{"id":"example"`},
		{"service unavailable", http.StatusServiceUnavailable, `{"message":"please wait"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "0")
				w.Header().Set("X-Request-ID", "write-failure")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			client := clusterWriteClient(t, server.URL)
			receipt, err := client.ScaleCluster(t.Context(), "region", "project", "example", clusterScaleRequest(t))
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status || apiErr.RequestID != "write-failure" ||
				receipt.Decoded() || receipt.Value.Operation != nil || string(receipt.Answer.Body) != tc.body {
				t.Fatalf("receipt = %+v, error = %v", receipt, err)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("sent %d scale requests, want one", got)
			}
		})
	}
}

func TestClusterDeleteRequires204AndPreservesCompleteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		truncated  bool
	}{
		{name: "accepted", status: http.StatusNoContent},
		{name: "unexpected success", status: http.StatusOK, body: `{"id":"example"}`},
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `{"error":{"message":"unavailable"}}`},
		{name: "truncated not found", status: http.StatusNotFound, body: `{"error":{"message":"not found"}}`, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				attempts.Add(1)
				if req.Method != http.MethodDelete || !strings.HasSuffix(req.URL.Path, "/clusters/example") {
					http.Error(w, "unexpected operation", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", "delete-answer")
				if tc.truncated {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+1))
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)

			client := clusterWriteClient(t, server.URL)
			answer, err := client.DeleteCluster(t.Context(), "region", "project", "example")
			if got := attempts.Load(); got != 1 {
				t.Fatalf("sent %d deletes, want one", got)
			}
			if tc.truncated {
				if answer.HTTP != nil || len(answer.Body) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("truncated answer = %+v, error = %v", answer, err)
				}
				return
			}
			if answer.HTTP == nil || answer.HTTP.StatusCode != tc.status || string(answer.Body) != tc.body {
				t.Fatalf("answer = %+v, error = %v", answer, err)
			}
			if tc.status == http.StatusNoContent {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status || apiErr.RequestID != "delete-answer" {
				t.Fatalf("delete error = %v", err)
			}
		})
	}
}

func clusterWriteClient(t *testing.T, endpoint string) cluster.Client {
	t.Helper()
	wire, err := k0rdent.New(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return cluster.Client{Wire: wire.ClientInterface, Policy: behavior.DefaultRetryPolicy()}
}

func clusterScaleRequest(t *testing.T) k0rdent.ClusterScaleRequest {
	t.Helper()
	var request k0rdent.ClusterScaleRequest
	if err := json.Unmarshal([]byte(`{"nodePools":[{"id":"workers","nodeCount":2}]}`), &request); err != nil {
		t.Fatal(err)
	}
	return request
}
