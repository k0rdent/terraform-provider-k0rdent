package addresspool_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
)

func TestGetAddressPoolChecksReportedID(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		rejected    bool
	}{
		{name: "matching", reply: `{"id":"tenant","routable":true}`},
		{name: "matching absolute self link", reply: `{"id":"tenant","routable":true,"selfLink":"https://example.test/gateway/v1/regions/test-region/networking/address-pools/tenant"}`},
		{name: "omitted", reply: `{"routable":true}`},
		{name: "different", reply: `{"id":"other","routable":true}`, rejected: true},
		{name: "same ID from another region", reply: `{"id":"tenant","routable":true,"selfLink":"/v1/regions/other/networking/address-pools/tenant"}`, rejected: true},
		{name: "different pool in self link", reply: `{"routable":true,"selfLink":"/v1/regions/test-region/networking/address-pools/other"}`, rejected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := addressPoolClient(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/test-region/networking/address-pools/tenant" || req.Header.Get("X-Pool-Read") != "yes" {
					t.Fatalf("unexpected pool request to %s", req.URL.Path)
				}
				reply := poolJSONReply(http.StatusOK, test.reply)
				reply.Header.Set("X-Request-Id", "pool-read")
				return reply, nil
			})
			pool, answer, err := client.GetAddressPool(t.Context(), "test-region", "tenant", func(_ context.Context, req *http.Request) error {
				req.Header.Set("X-Pool-Read", "yes")
				return nil
			})
			if test.rejected {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "getAddressPool" || failure.StatusCode != http.StatusOK ||
					failure.RequestID != "pool-read" || pool != nil || answer.HTTP != nil {
					t.Fatalf("read returned %#v and %v", pool, err)
				}
				return
			}
			if err != nil || pool == nil || !pool.Routable || answer.HTTP == nil {
				t.Fatalf("read returned %#v and %v", pool, err)
			}
		})
	}
}

func TestListAddressPoolsRejectsAnInconsistentSelfLink(t *testing.T) {
	for _, link := range []string{
		"/v1/regions/other/networking/address-pools/tenant",
		"/v1/regions/test-region/networking/address-pools/other",
	} {
		client := addressPoolClient(t, func(_ *http.Request) (*http.Response, error) {
			reply := poolJSONReply(http.StatusOK, `{"addressPools":[{"id":"first"},{"id":"tenant","selfLink":"`+link+`"}]}`)
			reply.Header.Set("X-Request-Id", "pool-list")
			return reply, nil
		})
		page, err := client.ListAddressPools(t.Context(), "test-region", nil)
		failure, ok := errors.AsType[*k0rdent.APIError](err)
		if !ok || failure.Operation != "listAddressPools" || failure.RequestID != "pool-list" ||
			failure.StatusCode != http.StatusOK || !reflect.DeepEqual(page, k0rdent.AddressPoolPage{}) {
			t.Errorf("list returned %#v and %v for link %s", page, err, link)
		}
	}
}

func TestListAddressPoolsDistinguishesEmptyFromMissing(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		rejected    bool
	}{
		{name: "empty", reply: `{"addressPools":[],"totalCount":0}`},
		{name: "omitted", reply: `{"totalCount":0}`, rejected: true},
		{name: "null", reply: `{"addressPools":null,"totalCount":0}`, rejected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := addressPoolClient(t, func(_ *http.Request) (*http.Response, error) {
				return poolJSONReply(http.StatusOK, test.reply), nil
			})
			page, err := client.ListAddressPools(t.Context(), "test-region", nil)
			if test.rejected {
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listAddressPools" || failure.Message != "response is missing required array addressPools" ||
					!reflect.DeepEqual(page, k0rdent.AddressPoolPage{}) {
					t.Fatalf("list returned %#v and %v", page, err)
				}
				return
			}
			if err != nil || page.AddressPools == nil || len(page.AddressPools) != 0 || page.TotalCount == nil || *page.TotalCount != 0 {
				t.Fatalf("list returned %#v and %v", page, err)
			}
		})
	}
}

func TestListAddressPoolsPagingMetadata(t *testing.T) {
	for _, test := range []struct {
		name, paging, problem string
		params                *k0rdent.ListAddressPoolsParams
	}{
		{"cursor reply on offset request", `"nextPageToken":"more"`, "response returned a continuation cursor for an offset request", &k0rdent.ListAddressPoolsParams{Limit: new(int32(2))}},
		{"offset reply on cursor request", `"offset":0`, "", &k0rdent.ListAddressPoolsParams{PageSize: new(2)}},
		{"mixed reply on default request", `"totalCount":2,"nextPageToken":"more"`, "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := addressPoolClient(t, func(_ *http.Request) (*http.Response, error) {
				reply := poolJSONReply(http.StatusOK, `{"addressPools":[{"id":"tenant"}],`+test.paging+`}`)
				reply.Header.Set("X-Request-ID", "address-pool-page")
				return reply, nil
			})
			page, err := client.ListAddressPools(t.Context(), "test-region", test.params)
			if test.problem == "" {
				if err != nil || len(page.AddressPools) != 1 {
					t.Fatalf("cursor page returned %#v and %v", page, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listAddressPools" || failure.StatusCode != http.StatusOK ||
				failure.RequestID != "address-pool-page" || failure.Message != test.problem ||
				!reflect.DeepEqual(page, k0rdent.AddressPoolPage{}) {
				t.Fatalf("list returned %#v and %v", page, err)
			}
		})
	}
}

type poolResponse func(*http.Request) (*http.Response, error)

func (response poolResponse) Do(req *http.Request) (*http.Response, error) {
	return response(req)
}

func addressPoolClient(t *testing.T, response poolResponse) addresspool.Operations {
	t.Helper()
	wire, err := k0rdent.NewClient("https://example.test", k0rdent.WithHTTPClient(response))
	if err != nil {
		t.Fatal(err)
	}
	return addresspool.Operations{Wire: wire}
}

func poolJSONReply(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
