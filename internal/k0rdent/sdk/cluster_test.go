package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/oapi-codegen/nullable"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/lifecycle"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestClusterReadsApplyRequestEditorsToEveryPage(t *testing.T) {
	const collection = "/v1/regions/us-texas-1/projects/demo/compute/clusters"
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Read-Label") != "cluster-check" {
			t.Fatalf("request editor was skipped on %s", req.URL)
		}
		if req.URL.Path == collection+"/first" {
			return sdkJSONReply(http.StatusOK, `{"id":"first"}`), nil
		}
		if req.URL.Path != collection || req.URL.Query().Get("pageSize") != "1" {
			t.Fatalf("unexpected cluster list request %s", req.URL)
		}
		switch req.URL.Query().Get("pageToken") {
		case "":
			return sdkJSONReply(http.StatusOK, `{"clusters":[{"id":"first"}],"nextPageToken":"next"}`), nil
		case "next":
			return sdkJSONReply(http.StatusOK, `{"clusters":[{"id":"second"}]}`), nil
		default:
			t.Fatalf("unexpected cluster page token on %s", req.URL)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	label := func(_ context.Context, req *http.Request) error {
		req.Header.Set("X-Read-Label", "cluster-check")
		return nil
	}
	got, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "first", nil, label)
	if err != nil || got.Id != "first" {
		t.Fatalf("cluster = %q, error = %v", got.Id, err)
	}
	var ids []string
	params := &k0rdent.ListClustersParams{PageSize: new(1)}
	for row, err := range client.AllClusters(t.Context(), "us-texas-1", "demo", params, label) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.Id)
	}
	if !reflect.DeepEqual(ids, []string{"first", "second"}) || params.PageToken != nil {
		t.Fatalf("clusters = %v, original page token = %v", ids, params.PageToken)
	}
}

func TestSplitClusterScaleRequestsSendsSeparateDirections(t *testing.T) {
	up, down := sdk.SplitClusterScaleRequests(
		map[string]int64{"large": 4294967297, "empty": 0, "smaller": 1, "added": 3, "same": 2},
		map[string]int64{"large": 2, "empty": 1, "smaller": 4, "same": 2, "left-out": 7},
	)
	for _, tc := range []struct {
		name string
		body sdk.ClusterScaleRequest
		want string
	}{
		{"increase", up, `{"nodePools":[{"id":"added","nodeCount":3},{"id":"large","nodeCount":4294967297}]}`},
		{"decrease", down, `{"nodePools":[{"id":"empty","nodeCount":0},{"id":"smaller","nodeCount":1}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				const path = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example/scale"
				if req.Method != http.MethodPost || req.URL.Path != path {
					t.Fatalf("request = %s %s, want POST %s", req.Method, req.URL.Path, path)
				}
				got, err := io.ReadAll(req.Body)
				if err != nil || string(got) != tc.want {
					t.Fatalf("request = %s, error = %v, want %s", got, err, tc.want)
				}
				return sdkJSONReply(http.StatusOK, `{"id":"example"}`), nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ScaleCluster(t.Context(), "us-texas-1", "demo", "example", tc.body); err != nil {
				t.Fatal(err)
			}
		})
	}
	up, down = sdk.SplitClusterScaleRequests(map[string]int64{"same": 2}, map[string]int64{"same": 2})
	if len(up.NodePools) != 0 || len(down.NodePools) != 0 {
		t.Fatalf("unchanged pool produced scale requests: %+v and %+v", up, down)
	}
}

func TestClusterWritesPreserveWideCountsAndFieldPresence(t *testing.T) {
	const clusterType = "/v1/regions/us-texas-1/compute/cluster-types/cpu-general"
	const clusters = "/v1/regions/us-texas-1/projects/demo/compute/clusters"
	const wideCount int64 = 4294967297

	for _, test := range []struct {
		name, method, path, body string
		status                   int
		call                     func(*testing.T, *sdk.Client) (sdk.Cluster, error)
	}{
		{"create defaults", http.MethodPost, clusters, `{"clusterType":"` + clusterType + `"}`, http.StatusCreated,
			func(t *testing.T, client *sdk.Client) (sdk.Cluster, error) {
				return client.CreateCluster(t.Context(), "us-texas-1", "demo", sdk.NewClusterCreateRequest(clusterType))
			}},
		{"create overrides", http.MethodPost, clusters,
			`{"clusterType":"` + clusterType + `","auditPolicy":null,"nodePools":[{"id":"default"},{"id":"idle","nodeCount":0},{"id":"large","nodeCount":4294967297}],"tags":{}}`,
			http.StatusCreated, func(t *testing.T, client *sdk.Client) (sdk.Cluster, error) {
				request := sdk.NewClusterCreateRequest(clusterType)
				request.AuditPolicy = nullable.NewNullNullable[string]()
				request.Tags = new(map[string]string{})
				request.NodePools = []sdk.ClusterNodePoolCreateRequest{
					{ID: "default"}, {ID: "idle", NodeCount: new(int64(0))}, {ID: "large", NodeCount: new(wideCount)},
				}
				return client.CreateCluster(t.Context(), "us-texas-1", "demo", request)
			}},
		{"resize pools", http.MethodPost, clusters + "/example/scale",
			`{"nodePools":[{"id":"first","nodeCount":4294967297},{"id":"second","nodeCount":0}]}`, http.StatusOK,
			func(t *testing.T, client *sdk.Client) (sdk.Cluster, error) {
				return client.ScaleCluster(t.Context(), "us-texas-1", "demo", "example", sdk.ClusterScaleRequest{
					NodePools: []sdk.ClusterNodePoolScaleTarget{
						{ID: "first", NodeCount: wideCount}, {ID: "second", NodeCount: 0},
					},
				})
			}},
		{"clear security groups", http.MethodPatch, clusters + "/example", `{"securityGroups":[]}`, http.StatusAccepted,
			func(t *testing.T, client *sdk.Client) (sdk.Cluster, error) {
				return client.UpdateCluster(t.Context(), "us-texas-1", "demo", "example", sdk.ClusterUpdateRequest{SecurityGroups: new([]string{})})
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != test.method || req.URL.Path != test.path {
					t.Fatalf("request = %s %s, want %s %s", req.Method, req.URL.Path, test.method, test.path)
				}
				if got := req.Header.Get("Content-Type"); got != "application/json" {
					t.Fatalf("Content-Type = %q", got)
				}
				var got, want map[string]any
				decoder := json.NewDecoder(req.Body)
				decoder.UseNumber()
				if err := decoder.Decode(&got); err != nil {
					t.Fatal(err)
				}
				decoder = json.NewDecoder(strings.NewReader(test.body))
				decoder.UseNumber()
				if err := decoder.Decode(&want); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("request JSON = %+v, want %+v", got, want)
				}
				return &http.Response{
					StatusCode: test.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"example","nodeCount":4294967297}`)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			cluster, err := test.call(t, client)
			if err != nil || cluster.Id != "example" || cluster.NodeCount == nil || *cluster.NodeCount != wideCount {
				t.Fatalf("cluster = %+v, error = %v", cluster, err)
			}
		})
	}
}

const wideStageProgress = `{"executionId":"exec-wide","status":"running","progress":{
	"current":"stage-1","completed":4294967297,"total":4294967298,"percentComplete":99,
	"counts":{"done":4294967297,"failed":0,"inProgress":1,"pending":0,"skipped":0}}}`

func TestSDKClusterCountsStayWide(t *testing.T) {
	const resource = `{"id":"example","state":"active","nodeCount":4294967297,"operation":` + wideStageProgress + `,"nodePools":[
		{"id":"worker","displayName":"Worker pool","nodeCount":4294967297,"targetNodeCount":4294967299,
		 "progress":{"nodesReady":4294967297,"servers":{"acquiring":2,"deprovisioning":0,"failed":0,
		 "provisioned":4294967297,"provisioning":0,"releasing":0,"total":4294967299}}},
		{"id":"idle","nodeCount":0}]}`
	const page = `{"clusters":[` + resource + `],"totalCount":4294967298,"offset":0,"limit":1}`
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		body := resource
		if strings.HasSuffix(req.URL.Path, "/clusters") {
			body = page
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
	cluster, err := client.GetCluster(t.Context(), "us-texas-1", "demo", "example", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkWideCluster(t, cluster)
	list, err := client.ListClusters(t.Context(), "us-texas-1", "demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Clusters) != 1 || list.TotalCount == nil || *list.TotalCount != 4294967298 {
		t.Fatalf("unexpected cluster page: %+v", list)
	}
	checkWideCluster(t, list.Clusters[0])
}

func checkWideCluster(t *testing.T, cluster sdk.Cluster) {
	t.Helper()
	if cluster.Id != "example" || cluster.State == nil || *cluster.State != k0rdent.ClusterStateActive ||
		cluster.NodeCount == nil || *cluster.NodeCount != 4294967297 {
		t.Fatalf("unexpected cluster: %+v", cluster)
	}
	checkWideLifecycleProgress(t, cluster.Operation)
	if len(cluster.NodePools) != 2 {
		t.Fatalf("unexpected pools: %+v", cluster.NodePools)
	}
	pool := cluster.NodePools[0]
	if pool.Id != "worker" || pool.DisplayName == nil || *pool.DisplayName != "Worker pool" ||
		pool.NodeCount != 4294967297 || pool.TargetNodeCount == nil || *pool.TargetNodeCount != 4294967299 {
		t.Fatalf("unexpected worker pool: %+v", pool)
	}
	progress := pool.Progress
	if progress == nil || progress.NodesReady == nil || *progress.NodesReady != 4294967297 || progress.Servers == nil ||
		progress.Servers.Total != 4294967299 || progress.Servers.Provisioned != 4294967297 || progress.Servers.Acquiring != 2 {
		t.Fatalf("unexpected worker progress: %+v", progress)
	}
	idle := cluster.NodePools[1]
	if idle.NodeCount != 0 || idle.TargetNodeCount != nil || idle.Progress != nil {
		t.Fatalf("idle pool lost omitted fields: %+v", idle)
	}
}

func checkWideLifecycleProgress(t *testing.T, operation *lifecycle.Operation) {
	t.Helper()
	if operation == nil || operation.ExecutionId == nil || *operation.ExecutionId != "exec-wide" || operation.Progress == nil {
		t.Fatalf("operation = %+v", operation)
	}
	progress := operation.Progress
	if progress.Completed == nil || *progress.Completed != 4294967297 || progress.Total == nil || *progress.Total != 4294967298 ||
		progress.Counts == nil || progress.Counts.Done != 4294967297 || progress.Counts.InProgress != 1 ||
		progress.Current == nil || *progress.Current != "stage-1" || progress.PercentComplete == nil || *progress.PercentComplete != 99 {
		t.Fatalf("operation progress = %+v", progress)
	}
}

func TestClusterTypeRejectsMalformedNetworkSchemaVariant(t *testing.T) {
	for _, network := range []string{
		`{"id":"mgmt","vpc":"primary","type":"evpn","evpn":{"type":"l2vpn"},"mtu":"unreadable"}`,
		`{"id":"mgmt","vpc":"primary","type":"evpn","evpn":null}`,
		`{"id":"mgmt","vpc":"primary","type":"infiniband"}`,
		`{"id":"mgmt","vpc":"primary","type":"evpn","evpn":{"type":"l2vpn"},"nvlink":{}}`,
		`{"id":"mgmt","vpc":"primary","type":"nvlink","infiniband":{}}`,
	} {
		client := clusterTypeClient(t, `{"id":"example","networkSchema":{"networks":[`+network+`]}}`)
		value, err := client.GetClusterType(t.Context(), "us-texas-1", "example")
		var apiErr *k0rdent.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || value.Id != nil {
			t.Errorf("network %s returned a cluster type with ID %v and error %v", network, value.Id, err)
		}
		version, err := client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || version.Id != nil {
			t.Errorf("network %s returned a cluster type version with ID %v and error %v", network, version.Id, err)
		}
	}
}

func TestTemplateNetworkConstructors(t *testing.T) {
	const id, vpc = "fabric", "primary"
	var evpn sdk.NetworkSchemaEVPN
	evpn.Evpn.Type = "l3vpn"
	evpn.Mtu = new(int64(1500))
	evpn.DhcpEnabled = new(false)
	evpn.DnsServers = new([]string{})
	var ib k0rdent.NetworkSchemaInfiniBand
	ib.Infiniband.IpOverIb = new(false)

	for _, tc := range []struct {
		kind  string
		build func() (sdk.NetworkSchemaNetwork, error)
		wire  string
	}{
		{sdk.NetworkKindEVPN, func() (sdk.NetworkSchemaNetwork, error) {
			return sdk.NewEVPNTemplateNetwork(id, vpc, evpn)
		}, `{"id":"fabric","vpc":"primary","type":"evpn","evpn":{"type":"l3vpn"},"mtu":1500,"dhcpEnabled":false,"dnsServers":[]}`},
		{sdk.NetworkKindInfiniBand, func() (sdk.NetworkSchemaNetwork, error) {
			return sdk.NewInfiniBandTemplateNetwork(id, vpc, ib)
		}, `{"id":"fabric","vpc":"primary","type":"infiniband","infiniband":{"ipOverIb":false}}`},
		{sdk.NetworkKindNVLink, func() (sdk.NetworkSchemaNetwork, error) {
			return sdk.NewNVLinkTemplateNetwork(id, vpc, k0rdent.NetworkSchemaNVLink{})
		}, `{"id":"fabric","vpc":"primary","type":"nvlink"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			value, err := tc.build()
			if err != nil {
				t.Fatal(err)
			}
			_, isEVPN := value.AsEVPN()
			_, isIB := value.AsInfiniBand()
			_, isNVLink := value.AsNVLink()
			if value.ID != id || value.VPC != vpc || value.Type != tc.kind || isEVPN != (tc.kind == sdk.NetworkKindEVPN) ||
				isIB != (tc.kind == sdk.NetworkKindInfiniBand) || isNVLink != (tc.kind == sdk.NetworkKindNVLink) {
				t.Fatalf("constructed the wrong template network variant: %+v", value)
			}
			body, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			requireNetworkJSON(t, body, tc.wire)
			value.Type = "different"
			if body, err := json.Marshal(value); err == nil {
				t.Fatalf("marshaled mismatched template network: %s", body)
			}
		})
	}
}

func TestClusterTypeReadsFabricChoices(t *testing.T) {
	client := clusterTypeClient(t, `{"id":"example","displayName":"Example",
	    "uid":"4dfa9f1b-68a0-4908-9def-61729e926fa1","versionId":"7ecbfff3-cf4f-4d4b-b546-9d6c54e48db6",
	    "selfLink":"/v1/regions/us-texas-1/compute/cluster-types/example","status":"available","version":1,
	    "createdAt":"2026-01-02T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z","nodePools":[],
	    "networkSchema":{"vpcs":[{"id":"primary","backend":"nico"}],"networks":[
		{"id":"mgmt","vpc":"primary","type":"evpn","evpn":{"type":"l3vpn"},"dhcpEnabled":false,"dnsServers":[]},
		{"id":"fabric","vpc":"primary","type":"infiniband","infiniband":{"pkey":"0x1234"}},
		{"id":"gpu","vpc":"primary","type":"nvlink","nvlink":{"partition":"training"}},
		{"id":"custom","vpc":"primary","type":"future-fabric","future":{"pool":"shared"}}
	]}}`)
	value, err := client.GetClusterType(t.Context(), "us-texas-1", "example")
	if err != nil {
		t.Fatal(err)
	}
	if vpcs := value.NetworkSchema.Vpcs; len(vpcs) != 1 || vpcs[0].Id != "primary" {
		t.Fatalf("got VPCs %+v", vpcs)
	}
	networks := value.NetworkSchema.Networks
	if len(networks) != 4 || networks[0].ID != "mgmt" || networks[0].VPC != "primary" {
		t.Fatalf("got networks %+v", networks)
	}
	evpn, ok := networks[0].AsEVPN()
	if !ok || evpn.Evpn.Type != "l3vpn" || evpn.DhcpEnabled == nil || *evpn.DhcpEnabled || evpn.DnsServers == nil || len(*evpn.DnsServers) != 0 {
		t.Fatalf("EVPN settings = %+v, found %v", evpn, ok)
	}
	ib, ok := networks[1].AsInfiniBand()
	if !ok || ib.Infiniband.Pkey == nil || *ib.Infiniband.Pkey != "0x1234" {
		t.Fatalf("InfiniBand settings = %+v, found %v", ib, ok)
	}
	nvl, ok := networks[2].AsNVLink()
	if !ok || nvl.Nvlink == nil || nvl.Nvlink.Partition == nil || *nvl.Nvlink.Partition != "training" {
		t.Fatalf("NVLink settings = %+v, found %v", nvl, ok)
	}
	future := networks[3]
	_, isEVPN := future.AsEVPN()
	_, isIB := future.AsInfiniBand()
	_, isNVL := future.AsNVLink()
	if future.Type != "future-fabric" || future.ID != "custom" || future.VPC != "primary" || isEVPN || isIB || isNVL {
		t.Fatalf("future network settings = %+v", future)
	}
	future.ID = "renamed"
	wire, err := json.Marshal(future)
	if want := `{"future":{"pool":"shared"},"id":"renamed","type":"future-fabric","vpc":"primary"}`; err != nil || string(wire) != want {
		t.Fatalf("future network round trip = %s, %v", wire, err)
	}
}

func TestClusterTypeRejectsMalformedSubnetAllocation(t *testing.T) {
	for _, tt := range []struct{ name, fields string }{
		{"missing allocation", ``},
		{"mixed allocations", `,"cidr":"10.20.0.0/24","addressPool":"/pools/demo","prefixLength":24`},
		{"fixed CIDR and null pool", `,"cidr":"10.20.0.0/24","addressPool":null`},
		{"fixed CIDR with gateway", `,"cidr":"10.20.0.0/24","gateway":false`},
		{"empty pool reference", `,"addressPool":"","prefixLength":24`},
		{"missing prefix length", `,"addressPool":"/pools/demo"`},
		{"invalid prefix length", `,"addressPool":"/pools/demo","prefixLength":33`},
		{"null pool gateway", `,"addressPool":"/pools/demo","prefixLength":24,"gateway":null`},
		{"pool with allocator", `,"addressPool":"/pools/demo","prefixLength":24,"addressAllocator":{"backend":"flat"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := clusterTypeClient(t, `{"id":"example","networkSchema":{"subnets":[{"id":"subnet","network":"mgmt"`+tt.fields+`}]}}`)
			head, err := client.GetClusterType(t.Context(), "us-texas-1", "example")
			var apiErr *k0rdent.APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || head.Id != nil {
				t.Errorf("latest template returned ID %v and error %v", head.Id, err)
			}
			version, err := client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || version.Id != nil {
				t.Errorf("versioned template returned ID %v and error %v", version.Id, err)
			}
		})
	}
}

func TestClusterTypeReadsSubnetAllocations(t *testing.T) {
	client := clusterTypeClient(t, `{"id":"example","networkSchema":{"subnets":[
		{"id":"fixed","network":"mgmt","cidr":"10.20.0.0/24","excludeRanges":[],"addressAllocator":{"backend":"flat"}},
		{"id":"allocated","network":"mgmt","addressPool":"/pools/demo","prefixLength":32,"gateway":false},
		{"id":"default-gateway","network":"mgmt","addressPool":"/pools/demo","prefixLength":1},
		{"id":"future","network":"mgmt","futureAllocation":{"region":"demo"}}
	]}}`)
	for _, operation := range []struct {
		name string
		get  func() (sdk.ClusterType, error)
	}{
		{"head", func() (sdk.ClusterType, error) {
			return client.GetClusterType(t.Context(), "us-texas-1", "example")
		}},
		{"version", func() (sdk.ClusterType, error) {
			return client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			value, err := operation.get()
			if err != nil {
				t.Fatal(err)
			}
			subnets := value.NetworkSchema.Subnets
			if len(subnets) != 4 || subnets[0].ID != "fixed" || subnets[0].Network != "mgmt" ||
				subnets[0].ExcludeRanges == nil || len(subnets[0].ExcludeRanges) != 0 || subnets[1].ExcludeRanges != nil {
				t.Fatalf("lost common subnet fields or field presence: %+v", subnets)
			}
			fixed, ok := subnets[0].AsFixedCIDR()
			if !ok || fixed.CIDR != "10.20.0.0/24" || fixed.AddressAllocator == nil ||
				fixed.AddressAllocator.Backend == nil || *fixed.AddressAllocator.Backend != "flat" {
				t.Fatalf("fixed allocation = %+v, found %v", fixed, ok)
			}
			pool, ok := subnets[1].AsPoolCIDR()
			if !ok || pool.AddressPool != "/pools/demo" || pool.PrefixLength != 32 || pool.Gateway == nil || *pool.Gateway {
				t.Fatalf("pool allocation = %+v, found %v", pool, ok)
			}
			defaultGateway, ok := subnets[2].AsPoolCIDR()
			if !ok || defaultGateway.PrefixLength != 1 || defaultGateway.Gateway != nil {
				t.Fatalf("pool allocation without a gateway = %+v, found %v", defaultGateway, ok)
			}
			future := subnets[3]
			_, futureFixed := future.AsFixedCIDR()
			_, futurePool := future.AsPoolCIDR()
			if future.ID != "future" || futureFixed || futurePool {
				t.Fatalf("unknown allocation = %+v", future)
			}
			future.ID = "renamed"
			wire, err := json.Marshal(future)
			if want := `{"futureAllocation":{"region":"demo"},"id":"renamed","network":"mgmt"}`; err != nil || string(wire) != want {
				t.Fatalf("unknown allocation round trip = %s, %v", wire, err)
			}
		})
	}
}

func TestNetworkSchemaSubnetConstructorsEncodeOnlyTheSelectedAllocation(t *testing.T) {
	fixed, err := sdk.NewFixedNetworkSchemaSubnet("fixed", "mgmt", sdk.FixedSubnetAllocation{CIDR: "10.20.0.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	fixed.ExcludeRanges = []string{}
	pool, err := sdk.NewPoolNetworkSchemaSubnet("allocated", "mgmt", sdk.PoolSubnetAllocation{
		AddressPool: "/pools/demo", PrefixLength: 1, Gateway: new(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		subnet sdk.NetworkSchemaSubnet
		want   string
	}{
		{fixed, `{"cidr":"10.20.0.0/24","excludeRanges":[],"id":"fixed","network":"mgmt"}`},
		{pool, `{"addressPool":"/pools/demo","gateway":false,"id":"allocated","network":"mgmt","prefixLength":1}`},
	} {
		wire, err := json.Marshal(tt.subnet)
		if err != nil || string(wire) != tt.want {
			t.Errorf("subnet %s encoded as %s, %v", tt.subnet.ID, wire, err)
		}
	}
}

func TestClusterTypeReadsRouteChoices(t *testing.T) {
	const future = `{"to":{"futureDestination":{"name":"future"}},"via":{"futureGateway":"next"},"metric":4294967297}`
	client := clusterTypeWithRoutes(t, `[
		{"to":"0.0.0.0/0","via":"10.0.0.1","metric":0},
		{"to":{"cidrFromSubnet":{"name":"private"}},"via":{"gatewayFromSubnet":{"name":"uplink"}}},
		{"to":{"cidrFromRailsubnet":{"name":"rail"}}},`+future+`]`)
	for _, operation := range []struct {
		name string
		get  func() (sdk.ClusterType, error)
	}{
		{"head", func() (sdk.ClusterType, error) {
			return client.GetClusterType(t.Context(), "us-texas-1", "example")
		}},
		{"version", func() (sdk.ClusterType, error) {
			return client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			clusterType, err := operation.get()
			if err != nil {
				t.Fatal(err)
			}
			if clusterType.DisplayName != "Example" || len(clusterType.NodePools) != 1 || clusterType.NodePools[0].Id != "worker" {
				t.Fatalf("lost cluster type or pool fields: %+v", clusterType)
			}
			ethernet := clusterType.NodePools[0].NetworkAttachment.Ethernets["eth0"]
			if ethernet.Mtu == nil || *ethernet.Mtu != 1500 || len(ethernet.Routes) != 4 {
				t.Fatalf("lost Ethernet fields: %+v", ethernet)
			}
			want := []sdk.NetworkAttachmentRoute{
				{To: sdk.RouteCIDR("0.0.0.0/0"), Via: sdk.RouteIPv4Gateway("10.0.0.1"), Metric: new(int64(0))},
				{To: sdk.RouteSubnetCIDR{Subnet: k0rdent.NetworkAttachmentSubnetNameRef{Name: "private"}},
					Via: sdk.RouteSubnetGateway{Subnet: k0rdent.NetworkAttachmentSubnetNameRef{Name: "uplink"}}},
				{To: sdk.RouteRailSubnetCIDR{Subnet: k0rdent.NetworkAttachmentSubnetNameRef{Name: "rail"}}},
			}
			if !reflect.DeepEqual(ethernet.Routes[:3], want) {
				t.Fatalf("route choices = %+v, want %+v", ethernet.Routes[:3], want)
			}
			railWire, err := json.Marshal(ethernet.Routes[2])
			if want := `{"to":{"cidrFromRailsubnet":{"name":"rail"}}}`; err != nil || string(railWire) != want {
				t.Fatalf("rail route round trip returned %s, %v", railWire, err)
			}
			unknown := ethernet.Routes[3]
			_, unknownTo := unknown.To.(sdk.UnknownRouteChoice)
			_, unknownVia := unknown.Via.(sdk.UnknownRouteChoice)
			if !unknownTo || !unknownVia || unknown.Metric == nil || *unknown.Metric != 4294967297 {
				t.Fatalf("future route choices = %+v", unknown)
			}
			wire, err := json.Marshal(unknown)
			if err != nil || string(wire) != future {
				t.Fatalf("future route round trip returned %s, %v", wire, err)
			}
		})
	}
}

func TestSDKClusterTypeAttachmentIndicesStayWide(t *testing.T) {
	client := clusterTypeClient(t, `{"id":"example","nodePools":[{"id":"worker","networkAttachment":{
		"infinibands":{
			"ib0":{"connectToNetwork":"fabric","deviceInstance":4294967297,"isPhysical":false,"virtualFunctionId":4294967298},
			"ib1":{"connectToNetwork":"fabric","deviceInstance":0}
		},
		"nvlinks":{
			"gpu0":{"connectToNetwork":"gpu","deviceInstance":4294967299},
			"gpu1":{"connectToNetwork":"gpu"}
		}
	}}]}`)
	for _, versioned := range []bool{false, true} {
		name := "latest"
		if versioned {
			name = "version"
		}
		t.Run(name, func(t *testing.T) {
			var template sdk.ClusterType
			var err error
			if versioned {
				template, err = client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
			} else {
				template, err = client.GetClusterType(t.Context(), "us-texas-1", "example")
			}
			if err != nil || len(template.NodePools) != 1 {
				t.Fatalf("cluster type = %+v, error = %v", template, err)
			}
			attachment := template.NodePools[0].NetworkAttachment
			if attachment.Infinibands == nil || attachment.Nvlinks == nil {
				t.Fatalf("lost attachment fields: %+v", attachment)
			}
			ib, zero := (*attachment.Infinibands)["ib0"], (*attachment.Infinibands)["ib1"]
			if ib.ConnectToNetwork != "fabric" || ib.DeviceInstance == nil || *ib.DeviceInstance != 4294967297 ||
				ib.VirtualFunctionID == nil || *ib.VirtualFunctionID != 4294967298 ||
				zero.DeviceInstance == nil || *zero.DeviceInstance != 0 || zero.VirtualFunctionID != nil {
				t.Fatalf("InfiniBand attachments = %+v", *attachment.Infinibands)
			}
			gpu, omitted := (*attachment.Nvlinks)["gpu0"], (*attachment.Nvlinks)["gpu1"]
			if gpu.ConnectToNetwork != "gpu" || gpu.DeviceInstance == nil || *gpu.DeviceInstance != 4294967299 || omitted.DeviceInstance != nil {
				t.Fatalf("NVLink attachments = %+v", *attachment.Nvlinks)
			}
		})
	}
}

func TestClusterTypeRejectsMalformedRouteChoices(t *testing.T) {
	for _, tt := range []struct{ name, route string }{
		{"null destination", `{"to":null}`},
		{"two destination choices", `{"to":{"cidrFromSubnet":{"name":"private"},"cidrFromRailsubnet":{"name":"rail"}}}`},
		{"invalid destination reference", `{"to":{"cidrFromSubnet":{"name":7}}}`},
		{"invalid gateway reference", `{"to":"0.0.0.0/0","via":{"gatewayFromSubnet":{"name":7}}}`},
		{"empty CIDR", `{"to":""}`},
		{"noncanonical CIDR", `{"to":"192.0.2.1/24"}`},
		{"IPv6 CIDR", `{"to":"2001:db8::/32"}`},
		{"empty gateway", `{"to":"0.0.0.0/0","via":""}`},
		{"invalid gateway", `{"to":"0.0.0.0/0","via":"192.0.2.256"}`},
		{"IPv6 gateway", `{"to":"0.0.0.0/0","via":"2001:db8::1"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := clusterTypeWithRoutes(t, "["+tt.route+"]")
			for _, operation := range []struct {
				id   string
				read func() (sdk.ClusterType, error)
			}{
				{"getClusterType", func() (sdk.ClusterType, error) {
					return client.GetClusterType(t.Context(), "us-texas-1", "example")
				}},
				{"getClusterTypeVersion", func() (sdk.ClusterType, error) {
					return client.GetClusterTypeVersion(t.Context(), "us-texas-1", "example", uuid.New())
				}},
			} {
				value, err := operation.read()
				var apiErr *k0rdent.APIError
				if len(value.NodePools) != 0 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || apiErr.Operation != operation.id {
					t.Errorf("%s returned %+v, %v", operation.id, value, err)
				}
			}
		})
	}
}

func clusterTypeWithRoutes(t *testing.T, routes string) *sdk.Client {
	const prefix = `{"displayName":"Example","nodePools":[{"id":"worker","networkAttachment":{"ethernets":{"eth0":{"mtu":1500,"routes":`
	const suffix = `}}}}]}`
	return clusterTypeClient(t, prefix+routes+suffix)
}

func clusterTypeClient(t *testing.T, body string) *sdk.Client {
	t.Helper()
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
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
	return client
}
