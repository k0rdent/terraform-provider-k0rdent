package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

func TestSDKGetNetworkReportsMalformedSubnets(t *testing.T) {
	const path = "/v1/regions/test-region/projects/test-project/networking/networks/net-99"
	const private = "fixture-private-network-value"
	attempts := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		if req.Method != http.MethodGet || req.URL.Path != path {
			t.Fatalf("sent %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header: http.Header{
				"Content-Type":      {"application/json"},
				"X-Kong-Request-Id": {"gateway-malformed"},
				"X-Request-Id":      {"server-malformed"},
			},
			Body:    io.NopCloser(strings.NewReader(`{"id":"net-99","type":"evpn","subnets":{"private":"` + private + `"}}`)),
			Request: req,
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	network, err := client.GetNetwork(t.Context(), "test-region", "test-project", "net-99")
	failure, ok := err.(*k0rdent.APIError)
	if attempts != 1 || !reflect.ValueOf(network).IsZero() || !ok ||
		failure.StatusCode != http.StatusOK || failure.Status != "200 OK" ||
		failure.Operation != "getNetwork" || failure.RequestID != "gateway-malformed" || failure.Body != nil {
		t.Fatalf("unexpected network, attempt count %d, or API error metadata, error type %T", attempts, err)
	}
	cause, ok := errors.AsType[*k0rdent.ResponseDecodeError](err)
	if !ok || cause.Kind != k0rdent.DecodeJSONType || cause.ExpectedKind != reflect.Slice || cause.Offset <= 0 {
		t.Fatalf("unexpected decode cause, type %T", failure.Unwrap())
	}
	if diagnostic := err.Error(); !strings.Contains(diagnostic, "200 OK: response JSON has a type mismatch") ||
		!strings.Contains(diagnostic, "requestId gateway-malformed") || strings.Contains(diagnostic, private) {
		t.Error("diagnostic lost the status, decode cause, or request ID, or exposed the body")
	}
}

func TestSDKNetworkWritesPreserveOptionalFields(t *testing.T) {
	const networks = "/v1/regions/us-texas-1/projects/demo/networking/networks"
	type captured struct {
		method, path string
		body         map[string]json.RawMessage
	}
	var writes []captured
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		writes = append(writes, captured{req.Method, req.URL.Path, body})
		status := http.StatusOK
		if req.Method == http.MethodPost {
			status = http.StatusCreated
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"example","type":"evpn","evpn":{"type":"l2vpn"}}`)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	request := sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new("example")}, sdk.NetworkEVPN{
		EVPN: sdk.EVPN{Type: "l2vpn"}, DHCPEnabled: new(false), DNSServers: []string{},
	})
	if _, writeErr := client.CreateNetwork(t.Context(), "us-texas-1", "demo", request); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, writeErr := client.UpdateNetwork(t.Context(), "us-texas-1", "demo", "example", sdk.NetworkUpdateRequest{
		Tags: new(map[string]string{}),
	}); writeErr != nil {
		t.Fatal(writeErr)
	}
	var create, update map[string]json.RawMessage
	if decodeErr := json.Unmarshal([]byte(`{"id":"example","type":"evpn","evpn":{"type":"l2vpn"},"dhcpEnabled":false,"dnsServers":[]}`), &create); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if decodeErr := json.Unmarshal([]byte(`{"tags":{}}`), &update); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	want := []captured{{http.MethodPost, networks, create}, {http.MethodPatch, networks + "/example", update}}
	if !reflect.DeepEqual(writes, want) {
		t.Fatalf("writes = %+v, want %+v", writes, want)
	}
}

func TestSDKNetworkCreateSendsAllFieldsForTheSelectedKind(t *testing.T) {
	const shared = `"id":"fabric","displayName":"Storage fabric","description":"Routes for storage","tags":{"workload":"storage"}`
	options := sdk.NetworkCreateOptions{
		ID: new("fabric"), DisplayName: new("Storage fabric"), Description: new("Routes for storage"),
		Tags: map[string]string{"workload": "storage"},
	}
	for _, tc := range []struct {
		kind, expected string
		request        sdk.NetworkCreateRequest
	}{
		{
			kind: "evpn",
			expected: `{` + shared + `,"type":"evpn","evpn":{"type":"l3vpn"},"mtu":9000,` +
				`"vlan":{"id":"120"},"dhcpEnabled":false,"dnsServers":["192.0.2.53","198.51.100.53"]}`,
			request: sdk.NewEVPNNetwork(options, sdk.NetworkEVPN{
				EVPN: sdk.EVPN{Type: "l3vpn"}, VLAN: &sdk.VLAN{ID: new("120")}, MTU: new(int64(9000)),
				DHCPEnabled: new(false), DNSServers: []string{"192.0.2.53", "198.51.100.53"},
			}),
		},
		{
			kind:     "infiniband",
			expected: `{` + shared + `,"type":"infiniband","infiniband":{"partition":"storage","pkey":"0x1234","index0":true,"ipOverIb":false}}`,
			request: sdk.NewInfiniBandNetwork(options, sdk.NetworkInfiniBand{InfiniBand: sdk.InfiniBand{
				Partition: new("storage"), PKey: new("0x1234"), Index0: new(true), IPOverIB: new(false),
			}}),
		},
		{
			kind:     "nvlink",
			expected: `{` + shared + `,"type":"nvlink","nvlink":{"partition":"processing"}}`,
			request:  sdk.NewNVLinkNetwork(options, sdk.NetworkNVLink{NVLink: &sdk.NVLink{Partition: new("processing")}}),
		},
		{
			kind:     "explicit empty VLAN",
			expected: `{"type":"evpn","evpn":{"type":"l2vpn"},"vlan":{}}`,
			request: sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{}, sdk.NetworkEVPN{
				EVPN: sdk.EVPN{Type: "l2vpn"}, VLAN: &sdk.VLAN{},
			}),
		},
		{
			kind:     "explicit empty NVLink",
			expected: `{"type":"nvlink","nvlink":{}}`,
			request:  sdk.NewNVLinkNetwork(sdk.NetworkCreateOptions{}, sdk.NetworkNVLink{NVLink: &sdk.NVLink{}}),
		},
		{
			kind:     "empty tags",
			expected: `{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"tags":{}}`,
			request: sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new("fabric"), Tags: map[string]string{}},
				sdk.NetworkEVPN{EVPN: sdk.EVPN{Type: "l2vpn"}}),
		},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				const path = "/v1/regions/us-texas-1/projects/demo/networking/networks"
				if req.Method != http.MethodPost || req.URL.Path != path {
					t.Fatalf("create requested %s %s", req.Method, req.URL.Path)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				requireNetworkJSON(t, body, tc.expected)
				return sdkJSONReply(http.StatusCreated, tc.expected), nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.CreateNetwork(t.Context(), "us-texas-1", "demo", tc.request); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func requireNetworkJSON(t *testing.T, actual []byte, expected string) {
	t.Helper()
	var got, want map[string]any
	if err := json.Unmarshal(actual, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON = %s, want %s", actual, expected)
	}
}

func TestSDKSubnetCreateReadAndListShareTheSubnetModel(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(server),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	const region, project, network = "us-texas-1", "demo", "typed-subnets"
	const addressPool = "/v1/regions/us-texas-1/networking/address-pools/tenant"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request := sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new(network)}, sdk.NetworkEVPN{EVPN: sdk.EVPN{Type: "l2vpn"}})
	if _, err := client.CreateNetwork(ctx, region, project, request); err != nil {
		t.Fatal(err)
	}
	if _, err := client.WaitForNetwork(ctx, region, project, network, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		created, err := client.CreateSubnet(ctx, region, project, network, k0rdent.SubnetCreateRequest{
			Id: new(id), AddressPool: addressPool, PrefixLength: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		checkSDKSubnet(t, created, id)
		settled, err := client.WaitForSubnet(ctx, region, project, network, id, 10*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		checkSDKSubnet(t, settled, id)
		if settled.Cidr == nil || *settled.Cidr == "" {
			t.Fatalf("active subnet %q has no CIDR: %+v", id, settled)
		}
	}
	params := &k0rdent.ListSubnetsParams{Limit: new(k0rdent.Limit(1))}
	page, err := client.ListSubnets(ctx, region, project, network, params)
	if err != nil || len(page.Subnets) != 1 || page.TotalCount == nil || *page.TotalCount != 2 {
		t.Fatalf("listed page = %+v, %v", page, err)
	}
	checkSDKSubnet(t, page.Subnets[0], "first")
	var ids []string
	for subnet, err := range client.AllSubnets(ctx, region, project, network, params) {
		if err != nil {
			t.Fatal(err)
		}
		if subnet.Id == nil {
			t.Fatalf("listed subnet has no ID: %+v", subnet)
		}
		ids = append(ids, *subnet.Id)
	}
	if !slices.Equal(ids, []string{"first", "second"}) {
		t.Fatalf("iterated subnets = %v", ids)
	}
	fabric, err := client.GetNetwork(ctx, region, project, network)
	if err != nil || len(fabric.Subnets) != len(ids) {
		t.Fatalf("network subnets = %+v, %v", fabric.Subnets, err)
	}
	for index, subnet := range fabric.Subnets {
		checkSDKSubnet(t, subnet, ids[index])
	}
}

func checkSDKSubnet(t *testing.T, subnet sdk.Subnet, id string) {
	t.Helper()
	if subnet.Id == nil || *subnet.Id != id || subnet.PrefixLength != 24 || subnet.Tags == nil || subnet.ExcludeRanges == nil {
		t.Fatalf("subnet %q = %+v", id, subnet)
	}
}

// ships-a-fake
func TestSDKFakeRejectsInvalidNetworkChoice(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	credential := k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil))
	client, err := k0rdent.New(server.Endpoint(), credential, k0rdent.WithTransport(server))
	if err != nil {
		t.Fatal(err)
	}
	// Use the raw builder so the SDK's typed constructors cannot prevent the
	// invalid payload before the fake receives it.
	const invalid = `{"id":"invalid-mixed-kind","type":"evpn","evpn":{"type":"l2vpn"},"nvlink":{"partition":"other"}}`
	response, err := client.CreateNetworkWithBodyWithResponse(t.Context(), "us-texas-1", "demo", "application/json", strings.NewReader(invalid))
	if err != nil {
		t.Fatal(err)
	}
	var refusal *k0rdent.APIError
	err = k0rdent.CheckResponse(response.HTTPResponse, response.Body)
	if !errors.As(err, &refusal) || refusal.StatusCode != http.StatusBadRequest || refusal.Reason != "INVALID_ARGUMENT" {
		t.Fatalf("fake accepted fields belonging to another network kind: %v", err)
	}
	lookup, err := client.GetNetworkWithResponse(t.Context(), "us-texas-1", "demo", "invalid-mixed-kind")
	if err != nil {
		t.Fatal(err)
	}
	if err := k0rdent.CheckResponse(lookup.HTTPResponse, lookup.Body); !errors.Is(err, k0rdent.ErrNotFound) {
		t.Fatalf("invalid request left a network behind: %v", err)
	}
}

// choice-fields, ships-a-fake
func TestSDKNetworkChoicesRoundTripThroughTheFake(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := server.ServiceAccount()
	transport := spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	const region, project = "us-texas-1", "demo"
	for _, example := range []struct {
		id      string
		kind    string
		request sdk.NetworkCreateRequest
		matches func(sdk.Network) bool
	}{
		{"sdk-evpn", sdk.NetworkKindEVPN,
			sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new("sdk-evpn")}, sdk.NetworkEVPN{
				EVPN: sdk.EVPN{Type: "l2vpn"}, DHCPEnabled: new(false),
			}), func(n sdk.Network) bool {
				evpn, ok := n.AsEVPN()
				return ok && evpn.Evpn.Type == "l2vpn" && evpn.DhcpEnabled != nil && !*evpn.DhcpEnabled
			}},
		{"sdk-infiniband", sdk.NetworkKindInfiniBand,
			sdk.NewInfiniBandNetwork(sdk.NetworkCreateOptions{ID: new("sdk-infiniband")}, sdk.NetworkInfiniBand{
				InfiniBand: sdk.InfiniBand{IPOverIB: new(false)},
			}), func(n sdk.Network) bool {
				ib, ok := n.AsInfiniBand()
				return ok && ib.Infiniband.IpOverIb != nil && !*ib.Infiniband.IpOverIb
			}},
		{"sdk-nvlink", sdk.NetworkKindNVLink,
			sdk.NewNVLinkNetwork(sdk.NetworkCreateOptions{ID: new("sdk-nvlink")}, sdk.NetworkNVLink{
				NVLink: &sdk.NVLink{Partition: new("test-partition")},
			}), func(n sdk.Network) bool {
				nvlink, ok := n.AsNVLink()
				return ok && nvlink.Nvlink != nil && nvlink.Nvlink.Partition != nil && *nvlink.Nvlink.Partition == "test-partition"
			}},
	} {
		t.Run(example.kind, func(t *testing.T) {
			created, err := client.CreateNetwork(t.Context(), region, project, example.request)
			if err != nil || created.ID != example.id || created.Type != example.kind || !example.matches(created) {
				t.Fatalf("create returned %q (%s), %v", created.ID, created.Type, err)
			}
			fetched, err := client.GetNetwork(t.Context(), region, project, example.id)
			if err != nil || fetched.ID != example.id || fetched.Type != example.kind || !example.matches(fetched) {
				t.Fatalf("read returned %q (%s), %v", fetched.ID, fetched.Type, err)
			}
		})
	}
}

// ships-a-fake, wait-end-states
func TestSDKVPCPeeringLifecycleAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	clientID, secret := server.ServiceAccount()
	transport := spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)
	client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(transport),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(clientID, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const region, project = "us-texas-1", "demo"
	const clusterType = "/v1/regions/us-texas-1/compute/cluster-types/cpu-general"
	const localCluster, remoteCluster = "sdk-local", "sdk-remote"
	const interval = 10 * time.Millisecond
	for _, id := range []string{localCluster, remoteCluster} {
		request := sdk.NewClusterCreateRequest(clusterType)
		request.Id = new(id)
		if _, err := client.CreateCluster(ctx, region, project, request); err != nil {
			t.Fatal(err)
		}
		if _, err := client.WaitForCluster(ctx, region, project, id, interval); err != nil {
			t.Fatal(err)
		}
	}
	const vpcBase = "/v1/regions/" + region + "/projects/" + project + "/networking/vpcs/"
	const localVPC, remoteVPC = "vpc-" + localCluster, "vpc-" + remoteCluster
	const id = "sdk-peering"
	created, err := client.CreateVPCPeering(ctx, region, project, localVPC, k0rdent.VPCPeeringCreateRequest{
		Id: new(id), RemoteVpc: vpcref.ReferenceURI(region, project, remoteVPC),
	})
	if err != nil || created.Uid == nil || created.LocalVpc == nil || *created.LocalVpc != vpcBase+localVPC ||
		created.RemoteVpc == nil || *created.RemoteVpc != vpcBase+remoteVPC {
		t.Fatalf("create returned %+v, %v", created, err)
	}
	active, err := client.WaitForVPCPeering(ctx, region, project, localVPC, id, interval)
	if err != nil || active.Uid == nil || *active.Uid != *created.Uid || active.State == nil || *active.State != "active" {
		t.Fatalf("wait returned %+v, %v", active, err)
	}
	page, err := client.ListVPCPeerings(ctx, region, project, localVPC, nil)
	if err != nil || len(page.Peerings) != 1 || page.Peerings[0].Uid == nil || *page.Peerings[0].Uid != *created.Uid {
		t.Fatalf("list returned %+v, %v", page, err)
	}
	if err := client.DeleteVPCPeering(ctx, region, project, localVPC, id); err != nil {
		t.Fatal(err)
	}
	if err := client.WaitForVPCPeeringDeletion(ctx, region, project, localVPC, id, interval); err != nil {
		t.Fatal(err)
	}
}

// choice-fields, odd-responses
func TestSDKNetworkResultCanBeReadForUnknownKindAndTransportFailure(t *testing.T) {
	t.Run("unknown kind", func(t *testing.T) {
		network, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"example","type":"future-kind","description":"old","fabric":{"size":4294967297},"evpn":42}`)),
			}, nil
		})
		if err != nil || network.ID != "example" || network.Type != "future-kind" {
			t.Fatalf("unknown kind = %q (%s), %v", network.ID, network.Type, err)
		}
		assertNoKnownNetworkVariant(t, network)
		network.ID = "edited"
		network.Description = nil
		wire, err := json.Marshal(network)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(wire, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["fabric"]) != `{"size":4294967297}` || string(fields["evpn"]) != "42" ||
			string(fields["id"]) != `"edited"` || fields["description"] != nil {
			t.Fatalf("unknown network round trip returned %s", wire)
		}
	})
	t.Run("lost connection", func(t *testing.T) {
		network, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		})
		assertNoKnownNetworkVariant(t, network)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("read error = %v, want %v", err, io.ErrUnexpectedEOF)
		}
	})
}

func TestSDKNetworkRejectsUnusableSuccessBodies(t *testing.T) {
	for _, body := range []string{
		"", "null", `{"id":`,
		`{"id":"example"}`,
		`{"id":"example","type":"evpn","infiniband":{}}`,
		`{"id":"example","type":"evpn","evpn":{}}`,
		`{"id":"example","type":"infiniband","infiniband":null}`,
		`{"id":"example","type":"evpn","evpn":{"type":"l2vpn"},"infiniband":{}}`,
		`{"id":"example","type":"infiniband","infiniband":{},"nvlink":{}}`,
		`{"id":"example","type":"nvlink","evpn":{"type":"l3vpn"}}`,
		`{"id":"example","type":"nvlink","nvlink":null}`,
	} {
		network, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"empty-body"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		var apiErr *k0rdent.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusOK || apiErr.RequestID != "empty-body" || network.ID != "" {
			t.Fatalf("body %q returned %+v, %v", body, network, err)
		}
		assertNoKnownNetworkVariant(t, network)
	}
}

func TestSDKNetworkAllowsNewEVPNServicesAndEmptyInfiniBandSettings(t *testing.T) {
	evpn, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, `{"type":"evpn","evpn":{"type":"future-service"}}`), nil
	})
	if fields, ok := evpn.AsEVPN(); err != nil || !ok || fields.Evpn.Type != "future-service" {
		t.Fatalf("EVPN service = %q, variant available = %t, error = %v", fields.Evpn.Type, ok, err)
	}
	infiniband, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, `{"type":"infiniband","infiniband":{}}`), nil
	})
	if _, ok := infiniband.AsInfiniBand(); err != nil || !ok {
		t.Fatalf("InfiniBand variant available = %t, error = %v", ok, err)
	}
}

func getNetworkWithTransport(t *testing.T, transport transportFunc) (sdk.Network, error) {
	t.Helper()
	policy := sdk.RetryPolicy{AttemptTimeout: time.Second}
	client, err := sdk.NewWithRetryPolicy("https://example.test", policy, k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	return client.GetNetwork(t.Context(), "us-texas-1", "demo", "example")
}

func assertNoKnownNetworkVariant(t *testing.T, network sdk.Network) {
	t.Helper()
	_, evpn := network.AsEVPN()
	_, infiniband := network.AsInfiniBand()
	_, nvlink := network.AsNVLink()
	if _, err := json.Marshal(network); evpn || infiniband || nvlink || err != nil {
		t.Fatalf("unexpected variant for %q: %v", network.Type, err)
	}
}

func TestSDKNetworkObservationUsesTheDecodedKindAndWideMTU(t *testing.T) {
	value, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, `{"id":"example","type":"evpn","state":"active","mtu":4294967297,"evpn":{"type":"l2vpn"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	value.Type = sdk.NetworkKindNVLink
	evpn, isEVPN := value.AsEVPN()
	_, isInfiniBand := value.AsInfiniBand()
	_, isNVLink := value.AsNVLink()
	if !isEVPN || isInfiniBand || isNVLink || evpn.Evpn.Type != "l2vpn" || evpn.Mtu == nil || *evpn.Mtu != 4294967297 {
		t.Fatalf("unexpected observed variant: %+v, EVPN=%t InfiniBand=%t NVLink=%t", evpn, isEVPN, isInfiniBand, isNVLink)
	}
	if wire, err := json.Marshal(value); err == nil {
		t.Fatalf("marshaled EVPN observation with an NVLink kind: %s", wire)
	}
}

func TestSDKNetworkObservationPreservesVPCAndFieldPresence(t *testing.T) {
	const expected = `{"id":"example","type":"evpn","state":"active","vpc":"primary","evpn":{"type":"l3vpn"},"vlan":{"id":"120"}}`
	value, err := getNetworkWithTransport(t, func(*http.Request) (*http.Response, error) {
		return sdkJSONReply(http.StatusOK, expected), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if value.VPC == nil || *value.VPC != "primary" {
		t.Fatalf("VPC = %v, want primary", value.VPC)
	}
	evpn, ok := value.AsEVPN()
	if !ok || evpn.Vlan == nil || evpn.Vlan.Id == nil || *evpn.Vlan.Id != "120" {
		t.Fatalf("EVPN observation = %+v, found = %t", evpn, ok)
	}
	body, err := value.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	requireNetworkJSON(t, body, expected)
}

func TestSDKNetworkMarshalReturnsTheEncodingError(t *testing.T) {
	value := sdk.Network{ID: "fabric", CreatedAt: new(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))}
	if body, err := value.MarshalJSON(); body != nil || err == nil {
		t.Fatalf("marshal returned %q, %v", body, err)
	}
}
