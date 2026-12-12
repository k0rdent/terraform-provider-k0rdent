package sdk_test

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestCreateVPCPeeringChecksReportedIdentity(t *testing.T) {
	const remote = "/v1/regions/r2/projects/p2/networking/vpcs/remote"
	for _, tc := range []struct {
		name, reply string
		refused     bool
	}{
		{name: "matching scoped links", reply: `{"id":"peer","localVpc":"local","remoteVpc":"https://api.test/proxy` + remote + `"}`},
		{name: "legacy remote ID", reply: `{"id":"peer","remoteVpc":"remote"}`},
		{name: "wrong peering", reply: `{"id":"other","localVpc":"local"}`, refused: true},
		{name: "wrong local VPC", reply: `{"id":"peer","localVpc":"other"}`, refused: true},
		{name: "wrong remote project", reply: `{"id":"peer","remoteVpc":"/v1/regions/r2/projects/other/networking/vpcs/remote"}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			client, err := sdk.New("https://api.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				posts++
				if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/vpcs/local/peerings") {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				reply := sdkJSONReply(http.StatusCreated, tc.reply)
				reply.Header.Set("X-Request-ID", "peering-create")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			row, err := client.CreateVPCPeering(t.Context(), "r", "p", "local", k0rdent.VPCPeeringCreateRequest{
				Id: new("peer"), RemoteVpc: remote,
			})
			if posts != 1 {
				t.Fatalf("sent %d create requests, want one", posts)
			}
			if tc.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "createVPCPeering" || failure.StatusCode != http.StatusCreated ||
					failure.RequestID != "peering-create" || !reflect.DeepEqual(row, k0rdent.VPCPeering{}) {
					t.Fatalf("create returned %#v and %v", row, err)
				}
			} else if err != nil || row.Id == nil || *row.Id != "peer" {
				t.Fatalf("create returned %#v and %v", row, err)
			}
		})
	}
}

func TestGetVPCPeeringChecksReportedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		refused     bool
	}{
		{name: "matching local link", reply: `{"id":"peer","region":"r","projectId":"p","localVpc":"https://api.test/prefix/v1/regions/r/projects/p/networking/vpcs/local"}`},
		{name: "omitted identity", reply: `{"state":"active"}`},
		{name: "different peering", reply: `{"id":"other"}`, refused: true},
		{name: "different region", reply: `{"region":"r2"}`, refused: true},
		{name: "different project", reply: `{"projectId":"p2"}`, refused: true},
		{name: "different local VPC", reply: `{"localVpc":"/v1/regions/r/projects/p/networking/vpcs/other"}`, refused: true},
		{name: "same VPC name in another project", reply: `{"localVpc":"/v1/regions/r/projects/p2/networking/vpcs/local"}`, refused: true},
		{name: "cross-project remote VPC", reply: `{"localVpc":"local","remoteVpc":"/v1/regions/r/projects/p2/networking/vpcs/remote"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New("https://api.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/r/projects/p/networking/vpcs/local/peerings/peer" {
					t.Fatalf("requested unexpected peering at %s", req.URL)
				}
				reply := sdkJSONReply(http.StatusOK, tc.reply)
				reply.Header.Set("X-Request-Id", "peering-get")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			row, err := client.GetVPCPeering(t.Context(), "r", "p", "local", "peer")
			if tc.refused {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "getVPCPeering" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "peering-get" || !reflect.DeepEqual(row, k0rdent.VPCPeering{}) {
					t.Fatalf("read returned %#v and %v", row, err)
				}
			} else if err != nil || reflect.DeepEqual(row, k0rdent.VPCPeering{}) {
				t.Fatalf("read returned %#v and %v", row, err)
			}
		})
	}
}

func TestListVPCPeeringsRefusesTheWholePageOnWrongLocalVPC(t *testing.T) {
	const body = `{"peerings":[{"id":"valid","localVpc":"local"},{"id":"other","localVpc":"other"}],"nextPageToken":"unused"}`
	client, err := sdk.New("https://api.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
		reply := sdkJSONReply(http.StatusOK, body)
		reply.Header.Set("X-Request-Id", "peering-list")
		return reply, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListVPCPeerings(t.Context(), "r", "p", "local", nil)
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.Operation != "listVPCPeerings" || failure.RequestID != "peering-list" ||
		page.Peerings != nil || page.NextPageToken != nil {
		t.Fatalf("list returned %#v and %v", page, err)
	}
	results := 0
	for row, err := range client.AllVPCPeerings(t.Context(), "r", "p", "local", nil) {
		results++
		if row.Id != nil || err == nil {
			t.Fatalf("iterator yielded %#v and %v", row, err)
		}
	}
	if results != 1 {
		t.Fatalf("iterator yielded %d results", results)
	}
}

func TestCreateVPCPeeringDoesNotRetryAnUnavailableWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client, err := sdk.New("https://api.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls != 1 || req.Method != http.MethodPost {
				t.Fatalf("peering create attempt %d used %s", calls, req.Method)
			}
			reply := sdkJSONReply(http.StatusServiceUnavailable, `{"message":"temporarily unavailable"}`)
			reply.Header.Set("X-Request-Id", "peering-unavailable")
			return reply, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.CreateVPCPeering(t.Context(), "r", "p", "local", k0rdent.VPCPeeringCreateRequest{RemoteVpc: "remote"})
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if !ok || failure.Operation != "createVPCPeering" || failure.StatusCode != http.StatusServiceUnavailable ||
			failure.RequestID != "peering-unavailable" || got.Id != nil || calls != 1 {
			t.Fatalf("peering create after %d requests = %+v, %v", calls, got, err)
		}
	})
}
