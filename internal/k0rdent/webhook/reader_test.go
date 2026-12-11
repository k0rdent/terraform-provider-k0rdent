package webhook_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

func TestListWebhookSubscriptionsPreservesWideCountersAndPresence(t *testing.T) {
	const body = `{"subscriptions":[{"secret_version":4294967298,"consecutive_failures":4294967297},{"consecutive_failures":0},{}]}`
	wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(roundTripper(func(req *http.Request) (*http.Response, error) {
		operation, _ := k0rdent.OperationIDFromContext(req.Context())
		if req.Method != http.MethodGet || operation != "listWebhookSubscriptions" {
			return nil, fmt.Errorf("unexpected operation %q with method %s", operation, req.Method)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	reader := webhook.FromClient(wire.ClientInterface, behavior.RetryPolicy{})
	result, err := reader.ListWebhookSubscriptions(t.Context())
	if err != nil || !result.Decoded() || len(result.Value.Subscriptions) != 3 {
		t.Fatalf("list returned %+v, %v", result.Value, err)
	}
	rows := result.Value.Subscriptions
	if rows[0].SecretVersion == nil || *rows[0].SecretVersion != 4294967298 ||
		rows[0].ConsecutiveFailures == nil || *rows[0].ConsecutiveFailures != 4294967297 ||
		rows[1].ConsecutiveFailures == nil || *rows[1].ConsecutiveFailures != 0 || rows[2].ConsecutiveFailures != nil {
		t.Fatalf("list lost counter values: %+v", rows)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
