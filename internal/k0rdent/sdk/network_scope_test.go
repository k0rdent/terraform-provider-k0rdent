package sdk_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestNetworkReplyMustMatchItsRequest(t *testing.T) {
	const anotherProject = `{"id":"sample","type":"evpn","evpn":{"type":"l2vpn"},"selfLink":"/v1/regions/region/projects/other/networking/networks/sample"}`
	const otherKind = `{"id":"sample","type":"infiniband","infiniband":{}}`
	for _, tc := range []struct {
		name, operation, method, body string
		status                        int
	}{
		{"named read", "getNetwork", http.MethodGet, anotherProject, http.StatusOK},
		{"read another name", "getNetwork", http.MethodGet, `{"id":"other","type":"evpn","evpn":{"type":"l2vpn"}}`, http.StatusOK},
		{"update", "updateNetwork", http.MethodPatch, anotherProject, http.StatusOK},
		{"create wrong kind", "createNetwork", http.MethodPost, otherKind, http.StatusCreated},
		{"list mixed scope", "listNetworks", http.MethodGet, `{"networks":[{"id":"local","type":"evpn","evpn":{"type":"l2vpn"}},` + anotherProject + `]}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://api.example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != tc.method {
					t.Errorf("method = %s, want %s", req.Method, tc.method)
				}
				reply := sdkJSONReply(tc.status, tc.body)
				reply.Header.Set("X-Request-ID", "wrong-network")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			var got sdk.Network
			var page sdk.NetworkPage
			switch tc.operation {
			case "getNetwork":
				got, err = client.GetNetwork(t.Context(), "region", "project", "sample")
			case "updateNetwork":
				got, err = client.UpdateNetwork(t.Context(), "region", "project", "sample", sdk.NetworkUpdateRequest{})
			case "createNetwork":
				body := sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new("sample")}, sdk.NetworkEVPN{EVPN: sdk.EVPN{Type: "l2vpn"}})
				got, err = client.CreateNetwork(t.Context(), "region", "project", body)
			case "listNetworks":
				page, err = client.ListNetworks(t.Context(), "region", "project", nil)
			}
			var failure *k0rdent.APIError
			if calls != 1 || got.ID != "" || page.Networks != nil || !errors.As(err, &failure) ||
				failure.RequestID != "wrong-network" || failure.Operation != tc.operation || failure.StatusCode != tc.status {
				t.Fatalf("network = %+v, page = %+v, error = %v, requests = %d", got, page, err, calls)
			}
		})
	}
}
