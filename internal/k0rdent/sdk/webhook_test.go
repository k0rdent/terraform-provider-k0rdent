package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

func TestSDKWebhookRejectsAnUnusableSecretReply(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	const secret = "synthetic-signing-secret"
	const at = "2026-12-06T10:00:00Z"
	for _, test := range []struct {
		name, body string
		rotate     bool
	}{
		{"create missing secret", `{"id":"` + id + `","created_at":"` + at + `"}`, false},
		{"create missing ID", `{"signing_secret":"` + secret + `","created_at":"` + at + `"}`, false},
		{"create missing timestamp", `{"id":"` + id + `","signing_secret":"` + secret + `"}`, false},
		{"rotate missing secret", `{"id":"` + id + `","rotated_at":"` + at + `","secret_version":2,"previous_secret_expires_at":null}`, true},
		{"rotate reply for another subscription", `{"id":"00000000-0000-4000-8000-000000000002","rotated_at":"` + at + `","secret_version":2,"previous_secret_expires_at":null,"signing_secret":"` + secret + `"}`, true},
		{"incomplete rotate reply for another subscription", `{"id":"00000000-0000-4000-8000-000000000002","signing_secret":"` + secret + `"}`, true},
		{"rotate invalid version", `{"id":"` + id + `","rotated_at":"` + at + `","secret_version":1,"previous_secret_expires_at":null,"signing_secret":"` + secret + `"}`, true},
		{"rotate missing expiry field", `{"id":"` + id + `","rotated_at":"` + at + `","secret_version":2,"signing_secret":"` + secret + `"}`, true},
		{"rotate missing timestamp", `{"id":"` + id + `","secret_version":2,"previous_secret_expires_at":null,"signing_secret":"` + secret + `"}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, operation := http.StatusCreated, "createWebhookSubscription"
			if test.rotate {
				status, operation = http.StatusOK, "rotateWebhookSubscriptionSecret"
			}
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodPost {
					t.Fatalf("webhook write used %s", req.Method)
				}
				reply := sdkJSONReply(status, test.body)
				reply.Header.Set("X-Request-ID", "webhook-receipt")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			if test.rotate {
				value, rotateErr := client.RotateWebhookSubscriptionSecret(t.Context(), uuid.MustParse(id), nil)
				if value != (sdk.RotateWebhookSubscriptionSecretResult{}) {
					t.Error("invalid rotation returned a partial receipt")
				}
				err = rotateErr
			} else {
				value, createErr := client.CreateWebhookSubscription(t.Context(), k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: "https://example.test/hooks"})
				if value != (k0rdent.CreateWebhookSubscriptionResult{}) {
					t.Error("invalid create returned a partial receipt")
				}
				err = createErr
			}
			var apiErr *k0rdent.APIError
			if calls != 1 || !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Operation != operation ||
				apiErr.RequestID != "webhook-receipt" || len(apiErr.Body) != 0 || strings.Contains(err.Error(), secret) {
				t.Fatal("unusable webhook reply did not return a safe typed error after one request")
			}
		})
	}
}

func TestSDKReadsAndMatchesWebhookSubscriptions(t *testing.T) {
	const oldID = "00000000-0000-4000-8000-000000000001"
	const newID = "00000000-0000-4000-8000-000000000002"
	const otherID = "00000000-0000-4000-8000-000000000003"
	const endpoint = "https://example.test/hooks"
	const oldRow = `{"id":"` + oldID + `","url":"` + endpoint + `","event_types":["io.k0rdent.workflow.cluster.create.v1"]}`
	const newRow = `{"id":"` + newID + `","url":"` + endpoint + `","event_types":[]}`
	const otherRow = `{"id":"` + otherID + `","url":"https://example.test/other"}`
	body := `{"subscriptions":[` + oldRow + `,{"url":"` + endpoint + `"},` + newRow + `,` + otherRow + `]}`
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected subscription read %s %s", req.Method, req.URL.Path)
		}
		return sdkJSONReply(http.StatusOK, body), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListWebhookSubscriptions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows := page.Subscriptions.Identified()
	if len(rows) != 3 || rows[0].ID() != oldID || rows[1].ID() != newID || rows[2].ID() != otherID ||
		len(page.Subscriptions) != 4 || page.Subscriptions[1].ID() != "" {
		t.Fatal("selecting identified rows changed the snapshot or its order")
	}
	old, found := rows.ByID(oldID)
	if !found || old.EventTypeFilter() == nil || !slices.Equal(*old.EventTypeFilter(), []string{"io.k0rdent.workflow.cluster.create.v1"}) {
		t.Fatal("lookup lost the explicit event filter")
	}
	created, found := page.Subscriptions.ByID(newID)
	if !found || created.EventTypeFilter() != nil || created.EventTypes == nil || rows[2].EventTypeFilter() != nil {
		t.Fatal("an empty or omitted event filter should match every event")
	}
	if absent, found := page.Subscriptions.ByID(""); found || absent.ID() != "" {
		t.Fatal("an unidentified row was returned as a match")
	}
}

func TestSDKWebhookLifecycleAgainstTheFakeContract(t *testing.T) {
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

	ctx := t.Context()
	const endpoint = "https://example.test/fake-delivery-history"
	created, err := client.CreateWebhookSubscription(ctx, k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: endpoint})
	if err != nil || created.Id == uuid.Nil || created.SigningSecret == "" {
		t.Fatalf("create did not return a subscription ID and signing secret: %v", err)
	}
	overlapping, err := client.RotateWebhookSubscriptionSecret(ctx, created.Id, nil)
	if err != nil || overlapping.Id != created.Id || overlapping.SigningSecret == "" || overlapping.SigningSecret == created.SigningSecret ||
		overlapping.SecretVersion != 2 || overlapping.PreviousSecretExpiresAt == nil {
		t.Fatalf("rotation with no options did not start the default overlap: %v", err)
	}
	rotated, err := client.RotateWebhookSubscriptionSecret(ctx, created.Id,
		&k0rdent.RotateWebhookSubscriptionSecretJSONRequestBody{Overlap: new(false)})
	if err != nil || rotated.Id != created.Id || rotated.SigningSecret == "" || rotated.SigningSecret == overlapping.SigningSecret ||
		rotated.SecretVersion != 3 || rotated.PreviousSecretExpiresAt != nil {
		t.Fatalf("immediate rotation did not return a new secret and version with no overlap: %v", err)
	}

	page, err := client.ListWebhookSubscriptions(ctx)
	if err != nil || len(page.Subscriptions) != 1 {
		t.Fatalf("listing returned %d subscriptions: %v", len(page.Subscriptions), err)
	}
	subscription := page.Subscriptions[0]
	if subscription.Id == nil || *subscription.Id != created.Id || subscription.Url == nil || *subscription.Url != endpoint ||
		subscription.SecretVersion == nil || *subscription.SecretVersion != rotated.SecretVersion {
		t.Fatal("listing did not return the rotated subscription")
	}

	first, err := client.ListWebhookDeliveries(ctx, created.Id, nil, func(_ context.Context, req *http.Request) error {
		req.URL.RawQuery = "limit=&cursor="
		return nil
	})
	if err != nil || len(first.Deliveries) == 0 || first.NextCursor == nil {
		t.Fatalf("empty paging options did not return the first page: %v", err)
	}

	var statuses []k0rdent.WebhookDeliveryStatus
	for delivery, err := range client.AllWebhookDeliveries(ctx, created.Id, &k0rdent.ListWebhookDeliveriesParams{Limit: new(1)}) {
		if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, delivery.Status)
	}
	if want := []k0rdent.WebhookDeliveryStatus{"queued", "failed", "failed", "delivered", "delivered"}; !slices.Equal(statuses, want) {
		t.Fatalf("delivery history = %v, want %v", statuses, want)
	}
	if err := client.DeleteWebhookSubscription(ctx, created.Id); err != nil {
		t.Fatal(err)
	}
	page, err = client.ListWebhookSubscriptions(ctx)
	if err != nil || len(page.Subscriptions) != 0 {
		t.Fatalf("listing after delete returned %d subscriptions: %v", len(page.Subscriptions), err)
	}
}

func TestNewestWebhookDeliveriesKeepsTheFirstObservation(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	var requests int
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		query := req.URL.Query()
		switch requests {
		case 1:
			if query.Get("limit") != "3" || query.Has("cursor") {
				t.Errorf("first query = %v", query)
			}
			return sdkJSONReply(http.StatusOK, `{"deliveries":[{"id":"`+first+`","attempts":4294967297}],"next_cursor":"next"}`), nil
		case 2:
			if query.Get("limit") != "2" || query.Get("cursor") != "next" {
				t.Errorf("second query = %v", query)
			}
			return sdkJSONReply(http.StatusOK, `{"deliveries":[{"id":"`+first+`","attempts":99},{"id":"`+second+`"}],"next_cursor":"next"}`), nil
		default:
			t.Fatalf("unexpected delivery page %d", requests)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := client.NewestWebhookDeliveries(t.Context(), uuid.New(), 3)
	var incomplete *sdk.IncompleteWebhookHistory
	if !errors.As(err, &incomplete) || len(rows) != 2 || rows[0].Id.String() != first || rows[0].Attempts != 4294967297 || rows[1].Id.String() != second {
		t.Fatalf("deliveries = %+v, error = %v", rows, err)
	}
}

func TestNewestWebhookDeliveriesDiscardsHistoryAfterARejectedPage(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if !req.URL.Query().Has("cursor") {
			return sdkJSONReply(http.StatusOK, `{"deliveries":[{"attempts":1}],"next_cursor":"next"}`), nil
		}
		return sdkJSONReply(http.StatusForbidden, `{"error":{"message":"page denied"}}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := client.NewestWebhookDeliveries(t.Context(), uuid.New(), 2)
	var refused *k0rdent.APIError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusForbidden || len(rows) != 0 {
		t.Fatalf("deliveries = %+v, error = %v", rows, err)
	}
}

func TestWebhookCreateKeepsTheRefusalForRecovery(t *testing.T) {
	const body = `{"error":{"code":409,"message":"subscription exists"}}`
	wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
		reply := sdkJSONReply(http.StatusConflict, body)
		reply.Header.Set("X-Request-Id", "webhook-conflict")
		return reply, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	writer := webhook.WritesFromClient(wire.ClientInterface, behavior.RetryPolicy{})
	receipt, err := writer.CreateWebhookSubscription(t.Context(), k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: "https://example.test/hooks"})
	response, raw := receipt.Answer.HTTP, receipt.Answer.Body
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusConflict || failure.RequestID != "webhook-conflict" ||
		response == nil || response.StatusCode != http.StatusConflict || string(raw) != body ||
		receipt.Value.SigningSecret != "" || receipt.RecoveryID != "" {
		t.Fatalf("webhook refusal lost its answer or reported a successful receipt: %v, %v", response, err)
	}
}

func TestLookupWebhookTwins(t *testing.T) {
	const filtered = "https://hooks.example.test/filtered"
	const allEvents = "https://hooks.example.test/all"
	const ready = "io.k0rdent.cluster.ready.v1"
	const deleted = "io.k0rdent.cluster.deleted.v1"
	client := startSDKFake(t)
	reader := webhook.FromClient(client.ClientInterface, behavior.RetryPolicy{})
	filteredID := seedSDKWebhook(t, client, filtered, []string{ready, deleted})
	allEventsID := seedSDKWebhook(t, client, allEvents, nil)

	for _, tc := range []struct {
		name, url, want string
		events          []string
	}{
		{name: "same set in a different order", url: filtered, events: []string{deleted, ready, ready}, want: filteredID},
		{name: "same URL with a different filter", url: filtered, events: []string{ready}},
		{name: "same filter with a different URL", url: filtered + "/other", events: []string{ready, deleted}},
		{name: "empty filter also matches the omitted filter", url: allEvents, events: []string{}, want: allEventsID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := reader.ListWebhookSubscriptions(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			snapshot := got.Value.Subscriptions
			matches := snapshot.Matching(tc.url, tc.events)
			if len(snapshot) != 2 {
				t.Fatalf("the snapshot has %d rows, want both seeded subscriptions", len(snapshot))
			}
			if tc.want == "" {
				if len(matches) != 0 {
					t.Fatalf("found %d matches, want none", len(matches))
				}
				return
			}
			if len(matches) != 1 || matches[0].Id == nil || matches[0].Id.String() != tc.want {
				t.Fatalf("matches = %+v, want the existing subscription %s", matches, tc.want)
			}
		})
	}
}

func seedSDKWebhook(t *testing.T, client *k0rdent.ClientWithResponses, endpoint string, events []string) string {
	t.Helper()
	body := k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: endpoint}
	if events != nil {
		body.EventTypes = &events
	}
	resp, err := client.CreateWebhookSubscriptionWithResponse(t.Context(), body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.JSON201 == nil {
		t.Fatalf("seed webhook answered HTTP %d", resp.StatusCode())
	}
	return resp.JSON201.Id.String()
}
