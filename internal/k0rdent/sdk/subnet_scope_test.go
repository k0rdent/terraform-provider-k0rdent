package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestSubnetAddressPoolMustBelongToTheNetworkRegion(t *testing.T) {
	const region, project, network = "us-texas-1", "demo", "pool-region-test"
	body := k0rdent.SubnetCreateRequest{
		Id: new("subnet"), PrefixLength: 24,
		AddressPool: "/v1/regions/us-oregon-1/networking/address-pools/tenant",
	}
	t.Run("typed client", func(t *testing.T) {
		requests := 0
		client, err := sdk.New("https://api.example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return sdkJSONReply(http.StatusCreated, `{"id":"subnet"}`), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.CreateSubnet(t.Context(), region, project, network, body)
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if !ok || failure.Operation != "createSubnet" || failure.StatusCode != 0 || failure.Reason != "INVALID_ARGUMENT" ||
			!strings.Contains(failure.Message, "network's region") || requests != 0 || !reflect.DeepEqual(got, sdk.Subnet{}) {
			t.Fatalf("subnet = %+v, error = %v, requests = %d", got, err, requests)
		}
	})
	t.Run("contract-checked fake", func(t *testing.T) {
		server, err := fake.New(fake.Options{})
		if err != nil {
			t.Fatal(err)
		}
		id, secret := server.ServiceAccount()
		credential := k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil))
		client, err := sdk.New(server.Endpoint(), k0rdent.WithTransport(server), credential)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := k0rdent.New(server.Endpoint(),
			k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)), credential)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := client.CreateNetwork(ctx, region, project, sdk.NewEVPNNetwork(
			sdk.NetworkCreateOptions{ID: new(network)}, sdk.NetworkEVPN{EVPN: sdk.EVPN{Type: "l2vpn"}},
		)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.WaitForNetwork(ctx, region, project, network, 10*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		reply, err := wire.CreateSubnetWithResponse(ctx, region, project, network, body)
		if err != nil {
			t.Fatal(err)
		}
		failure, ok := errors.AsType[*k0rdent.APIError](k0rdent.CheckResponse(reply.HTTPResponse, reply.Body))
		if !ok || failure.StatusCode != http.StatusBadRequest || failure.Reason != "INVALID_ARGUMENT" ||
			!strings.Contains(failure.Message, "in this region") {
			t.Fatalf("unexpected fake reply: status = %d, error = %v", reply.StatusCode(), failure)
		}
	})
}

func TestSubnetReplyMustBelongToTheRequestedNetwork(t *testing.T) {
	const other = `{"id":"subnet","selfLink":"/v1/regions/region/projects/project/networking/networks/other/subnets/subnet"}`
	const otherID = `{"id":"other"}`
	const absoluteOtherID = `{"id":"subnet","selfLink":"https://api.example.test/v1/regions/region/projects/project/networking/networks/wanted/subnets/other"}`
	const absoluteOtherRegion = `{"id":"subnet","selfLink":"https://api.example.test/v1/regions/other/projects/project/networking/networks/wanted/subnets/subnet"}`
	const parent = `{"id":"subnet","network":"https://api.example.test/v1/regions/region/projects/other/networking/networks/wanted"}`
	const mixedPage = `{"subnets":[{"id":"local"},` + other + `]}`
	for _, test := range []struct {
		name, method, operation, body string
		status                        int
	}{
		{"read another subnet link", http.MethodGet, "getSubnet", other, http.StatusOK},
		{"read another subnet id", http.MethodGet, "getSubnet", otherID, http.StatusOK},
		{"read another subnet id in absolute link", http.MethodGet, "getSubnet", absoluteOtherID, http.StatusOK},
		{"read another region in absolute link", http.MethodGet, "getSubnet", absoluteOtherRegion, http.StatusOK},
		{"read another parent link", http.MethodGet, "getSubnet", parent, http.StatusOK},
		{"list mixed networks", http.MethodGet, "listSubnets", mixedPage, http.StatusOK},
		{"list missing required array", http.MethodGet, "listSubnets", `{}`, http.StatusOK},
		{"list null required array", http.MethodGet, "listSubnets", `{"subnets":null}`, http.StatusOK},
		{"create", http.MethodPost, "createSubnet", other, http.StatusCreated},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://api.example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != test.method {
					t.Errorf("method = %s, want %s", req.Method, test.method)
				}
				reply := sdkJSONReply(test.status, test.body)
				reply.Header.Set("X-Request-ID", "subnet-scope")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var got sdk.Subnet
			var page sdk.SubnetPage
			switch test.operation {
			case "listSubnets":
				page, err = client.ListSubnets(t.Context(), "region", "project", "wanted", nil)
			case "getSubnet":
				got, err = client.GetSubnet(t.Context(), "region", "project", "wanted", "subnet")
			case "createSubnet":
				got, err = client.CreateSubnet(t.Context(), "region", "project", "wanted", k0rdent.SubnetCreateRequest{Id: new("subnet")})
			}
			var failure *k0rdent.APIError
			if calls != 1 || got.Id != nil || page.Subnets != nil || !errors.As(err, &failure) || failure.RequestID != "subnet-scope" ||
				failure.Operation != test.operation || failure.StatusCode != test.status {
				t.Fatalf("subnet = %+v, error = %v, calls = %d", got, err, calls)
			}
		})
	}
}
