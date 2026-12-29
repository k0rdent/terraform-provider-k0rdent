package sdk_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

// The API lets these calls omit their body. A request that does so must not
// announce a media type, because a strict server then tries to decode it.
func TestSDKOmittedBodyHasNoContentType(t *testing.T) {
	for _, test := range []struct {
		name string
		call func(*testing.T, *sdk.Client)
	}{
		{"rotateWebhookSubscriptionSecret", func(t *testing.T, client *sdk.Client) {
			_, _ = client.RotateWebhookSubscriptionSecret(t.Context(), uuid.MustParse("00000000-0000-4000-8000-000000000001"), nil)
		}},
		{"upgradeCluster", func(t *testing.T, client *sdk.Client) {
			_, _ = client.UpgradeCluster(t.Context(), "us-texas-1", "proj-one", "cluster-one", nil)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if values, found := req.Header["Content-Type"]; found {
					t.Errorf("the request has no body but sends Content-Type %q", values)
				}
				if req.Body != nil && req.Body != http.NoBody {
					body, err := io.ReadAll(req.Body)
					if err != nil || len(body) != 0 {
						t.Errorf("the request sends a body of %d bytes, read error %v", len(body), err)
					}
				}
				return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			test.call(t, client)
			if calls != 1 {
				t.Fatalf("the call sent %d requests, want 1", calls)
			}
		})
	}
}
