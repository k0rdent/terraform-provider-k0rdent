package cluster_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
)

func TestLayeredClusterReadsPreserveWideCounts(t *testing.T) {
	const item = `{"id":"clusters-test","state":"active","nodeCount":4294967300,"nodePools":[{"id":"pool","nodeCount":4294967299,"targetNodeCount":4294967301}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if req.URL.Query().Has("offset") {
			_, _ = fmt.Fprintf(w, `{"offset":0,"limit":1,"totalCount":1,"clusters":[%s]}`, item)
			return
		}
		_, _ = fmt.Fprint(w, item)
	}))
	defer server.Close()
	wire, policy, err := behavior.Connect(server.URL, behavior.DefaultRetryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	client := cluster.Client{Wire: wire, Policy: policy}
	check := func(got cluster.Observation) {
		t.Helper()
		if got.NodeCount == nil || *got.NodeCount != 4294967300 || len(got.NodePools) != 1 ||
			got.NodePools[0].NodeCount != 4294967299 || got.NodePools[0].TargetNodeCount == nil ||
			*got.NodePools[0].TargetNodeCount != 4294967301 {
			t.Fatalf("cluster counts = %+v", got)
		}
	}
	got, err := client.WaitForCluster(t.Context(), "region", "project", "clusters-test", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	check(got)
	var ids []string
	for got, err := range client.AllClusters(t.Context(), "region", "project", nil) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, got.Id)
		check(got)
	}
	if !slices.Equal(ids, []string{"clusters-test"}) {
		t.Fatalf("listed clusters = %v", ids)
	}
}

func TestClusterReadPreservesWideProgressCounts(t *testing.T) {
	const wide int64 = 4294967297
	const observation = `{"id":"cluster","state":"updating","operation":{"executionId":"example","status":"running",
		"progress":{"current":"waiting-for-nodes","total":4294967297,"completed":0,
		"counts":{"done":0,"failed":0,"inProgress":1,"pending":4294967297,"skipped":0}}},
		"nodePools":[{"id":"pool","nodeCount":1,"progress":{"nodesReady":0,"servers":{
		"acquiring":4294967297,"deprovisioning":0,"failed":0,"provisioned":0,"provisioning":0,"releasing":0,"total":4294967297}}},
		{"id":"idle","nodeCount":0}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("includeStages") != "true" {
			http.Error(w, "missing includeStages", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, observation)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := cluster.Client{Wire: wire.ClientInterface}
	got, err := client.GetCluster(t.Context(), "region", "project", "cluster", &k0rdent.GetClusterParams{IncludeStages: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	operation := got.Value.Operation
	if operation == nil || operation.ExecutionId == nil || *operation.ExecutionId != "example" || operation.Progress == nil {
		t.Fatalf("operation = %+v", operation)
	}
	stages := operation.Progress
	if stages.Total == nil || *stages.Total != wide || stages.Completed == nil || *stages.Completed != 0 ||
		stages.Counts == nil || stages.Counts.Pending != wide || stages.Current == nil || *stages.Current != "waiting-for-nodes" {
		t.Fatalf("stage progress = %+v", stages)
	}
	pools := got.Value.NodePools
	if len(pools) != 2 || pools[1].Progress != nil {
		t.Fatalf("node pools = %+v", pools)
	}
	progress := pools[0].Progress
	if progress == nil || progress.NodesReady == nil || *progress.NodesReady != 0 || progress.Servers == nil ||
		progress.Servers.Total != wide || progress.Servers.Acquiring != wide {
		t.Fatalf("pool progress = %+v", progress)
	}
}

func TestLayeredClusterReturnsTypedOddResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-ID", "odd-cluster")
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	defer server.Close()
	wire, err := k0rdent.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := cluster.Client{Wire: wire.ClientInterface}
	got, err := client.GetCluster(t.Context(), "region", "project", "clusters-test", nil)
	var typed *k0rdent.APIError
	if !errors.As(err, &typed) || typed.Operation != "getCluster" || typed.StatusCode != http.StatusBadGateway ||
		typed.RequestID != "odd-cluster" || got.Decoded() || got.Value.NodeCount != nil {
		t.Fatalf("cluster read = %+v, %v", got, err)
	}
}

func TestClusterListAcceptsLegacyEmptyPagesAndRejectsAnOmittedContinuation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "cluster-list")
		if req.URL.Query().Get("pageToken") == "next" {
			_, _ = fmt.Fprint(w, `{"nextPageToken":"more"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(server.Close)
	wire, err := k0rdent.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := cluster.Client{Wire: wire.ClientInterface}
	got, err := client.ListClusters(t.Context(), "region", "project", nil)
	if err != nil || !got.Decoded() || len(got.Value.Clusters) != 0 {
		t.Fatalf("legacy empty list = %+v, %v", got, err)
	}
	got, err = client.ListClusters(t.Context(), "region", "project", &k0rdent.ListClustersParams{PageToken: new("next")})
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || got.Decoded() || failure.Operation != "listClusters" || failure.RequestID != "cluster-list" ||
		failure.Message != "response is missing required array clusters" {
		t.Fatalf("omitted continuation = %+v, %v", got, err)
	}
}

func TestClusterLifecycleReadPreservesPartialReports(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		state      k0rdent.ClusterState
		reason     *k0rdent.StateReason
		operation  *k0rdent.Operation
	}{
		{name: "omitted", wire: `{}`},
		{name: "operation without state", wire: `{"operation":{"executionId":"op","status":"running"}}`,
			operation: &k0rdent.Operation{ExecutionId: new("op"), Status: new(k0rdent.OperationStatusRunning)}},
		{name: "unrecognized state", wire: `{"state":"paused","stateReason":"FUTURE_REASON","operation":{"completedAt":"2026-01-02T03:04:05Z"}}`,
			state: "paused", reason: new(k0rdent.StateReason("FUTURE_REASON")),
			operation: &k0rdent.Operation{CompletedAt: new(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observation cluster.Observation
			if err := json.Unmarshal([]byte(tc.wire), &observation); err != nil {
				t.Fatal(err)
			}
			if state := cluster.LifecycleState(observation); state != tc.state {
				t.Errorf("state = %q, want %q", state, tc.state)
			}
			if !reflect.DeepEqual(observation.StateReason, tc.reason) ||
				!reflect.DeepEqual(observation.Operation, lifecycle.FromWire(tc.operation)) {
				t.Errorf("reason or operation changed: %+v", observation)
			}
		})
	}
}

func TestFromWirePreservesEmbeddedInstances(t *testing.T) {
	var wire k0rdent.Cluster
	const body = `{"id":"cluster","nodePools":[{"id":"populated","nodeCount":1,"instances":{"instances":[{"id":"host","inventory":{"cpu":{"cores":16},"nics":{"ethernet":0}}}],"nextPageToken":"more"}},{"id":"empty","nodeCount":0,"instances":{"instances":[]}},{"id":"omitted","nodeCount":0}]}`
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatal(err)
	}
	pools := cluster.FromWire(wire).NodePools
	if len(pools) != 3 {
		t.Fatalf("pools = %+v", pools)
	}
	populated, empty, omitted := pools[0].Instances, pools[1].Instances, pools[2].Instances
	if populated == nil || populated.Instances == nil || len(*populated.Instances) != 1 ||
		populated.NextPageToken == nil || *populated.NextPageToken != "more" {
		t.Fatalf("populated instance page = %+v", populated)
	}
	if empty == nil || empty.Instances == nil || *empty.Instances == nil || len(*empty.Instances) != 0 || omitted != nil {
		t.Fatalf("empty instance page = %+v, omitted = %+v", empty, omitted)
	}
	host := (*populated.Instances)[0]
	if host.Id == nil || *host.Id != "host" || host.Inventory == nil || host.Inventory.CPU == nil ||
		host.Inventory.CPU.Cores == nil || *host.Inventory.CPU.Cores != 16 || host.Inventory.NICs == nil ||
		host.Inventory.NICs.Ethernet == nil || *host.Inventory.NICs.Ethernet != 0 || host.Inventory.GPU != nil {
		t.Fatalf("instance observation = %+v", host)
	}
}
