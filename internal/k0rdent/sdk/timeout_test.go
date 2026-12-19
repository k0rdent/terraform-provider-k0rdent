package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestSDKCreatesUseTheCallerTimeout(t *testing.T) {
	for _, test := range []struct {
		name     string
		options  []k0rdent.Option
		deadline time.Duration
		wantErr  error
	}{
		{name: "default read cap", deadline: time.Minute},
		{name: "explicit read cap", options: []k0rdent.Option{k0rdent.WithTimeout(time.Second)}, deadline: time.Minute},
		{name: "caller deadline", deadline: 40 * time.Second, wantErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts int
				transport := transportFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					if req.Method != http.MethodPost {
						t.Fatalf("create used %s", req.Method)
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(45 * time.Second):
						return sdkJSONReply(http.StatusCreated, `{"id":"example","type":"evpn","evpn":{"type":"l2vpn"}}`), nil
					}
				})
				options := append([]k0rdent.Option{k0rdent.WithTransport(transport)}, test.options...)
				client, err := sdk.New("https://example.test", options...)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), test.deadline)
				defer cancel()
				request := sdk.NewEVPNNetwork(sdk.NetworkCreateOptions{ID: new("example")}, sdk.NetworkEVPN{EVPN: sdk.EVPN{Type: "l2vpn"}})
				got, err := client.CreateNetwork(ctx, "region", "project", request)
				if attempts != 1 || !errors.Is(err, test.wantErr) || (test.wantErr == nil && got.ID != "example") {
					t.Fatalf("create returned %q, %v after %d attempts, want error %v", got.ID, err, attempts, test.wantErr)
				}
			})
		})
	}
}

func TestSDKZeroTimeoutDisablesTheReadCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(45 * time.Second):
				return sdkJSONReply(http.StatusOK, `{"id":"example","type":"evpn","evpn":{"type":"l2vpn"}}`), nil
			}
		})
		client, err := sdk.New("https://example.test", k0rdent.WithTimeout(0), k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		got, err := client.GetNetwork(ctx, "region", "project", "example")
		if err != nil || got.ID != "example" {
			t.Fatalf("read returned %q, %v", got.ID, err)
		}
	})
}
