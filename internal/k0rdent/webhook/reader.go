package webhook

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook/history"
)

// FromWire converts a generated webhook subscription into the shared
// Subscription, widening the two counters to int64.
func FromWire(row k0rdent.WebhookSubscription) Subscription {
	return Subscription{
		subscriptionFields:  subscriptionFields(row),
		ConsecutiveFailures: widen(row.ConsecutiveFailures),
		SecretVersion:       widen(row.SecretVersion),
	}
}

func widen(n *int) *int64 {
	if n == nil {
		return nil
	}
	return new(int64(*n))
}

// Reader runs the shared webhook read operations against one wire client. The
// retry policy is applied to every call.
type Reader struct {
	wire   k0rdent.ClientInterface
	policy behavior.RetryPolicy
}

// FromClient builds a Reader that sends through wire and retries according to
// policy.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Reader {
	return Reader{wire: wire, policy: policy}
}

// ListWebhookSubscriptions reads the subscriptions the account owns. The
// result keeps the HTTP answer for diagnostics and reports whether the page
// decoded.
func (r Reader) ListWebhookSubscriptions(ctx context.Context) (behavior.Result[SubscriptionPage], error) {
	return behavior.Receive[SubscriptionPage](ctx, r.policy, http.MethodGet, "listWebhookSubscriptions", http.StatusOK,
		func(ctx context.Context) (*http.Response, error) {
			return r.wire.ListWebhookSubscriptions(ctx)
		})
}

// ListWebhookDeliveries reads one page of deliveries for one subscription. A
// nil params sends the server defaults, and the result keeps the HTTP answer
// for diagnostics.
func (r Reader) ListWebhookDeliveries(ctx context.Context, id uuid.UUID, params *k0rdent.ListWebhookDeliveriesParams) (behavior.Result[history.WebhookDeliveryPage], error) {
	return behavior.Receive[history.WebhookDeliveryPage](ctx, r.policy, http.MethodGet, "listWebhookDeliveries", http.StatusOK,
		func(ctx context.Context) (*http.Response, error) {
			return r.wire.ListWebhookDeliveries(ctx, id, params)
		})
}
