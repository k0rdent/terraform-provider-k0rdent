package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const otherWebhookURL = "https://hooks.example.test/elsewhere"

// `adopt_uid` names one subscription. If the configuration doesn't describe that
// one, a create would make a second beside it. The API can't change a filter or
// a URL, so a takeover can't settle the difference either.
func TestAWebhookThatDiffersFromAdoptUIDIsRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change map[string]any
		says   []string
	}{
		"event_types left out": {map[string]any{"event_types": nil}, []string{"`event_types`", "io.k0rdent.cluster.ready.v1"}},
		"other event_types":    {map[string]any{"event_types": []any{"io.k0rdent.cluster.failed.v1"}}, []string{"`event_types`", "io.k0rdent.cluster.ready.v1"}},
		"another url":          {map[string]any{"url": otherWebhookURL}, []string{"`url`"}},
		"a UUID no list has":   {map[string]any{adoptUIDAttribute: otherDeleteUID}, []string{otherDeleteUID, "isn't in the list", "remove `adopt_uid`"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := adoptableWebhook(t)
			w.set(tc.change)
			done := w.apply()
			if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
				t.Errorf("want a refusal of the apply alone and no row, got %q %q %+v", done.planErrs, done.applyErrs, done.row)
			}
			containsAll(t, "the plan's warning", strings.Join(done.planWarns, "\n"), append(tc.says, "`adopt_uid`")...)
			containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), append(tc.says, "`adopt_uid`", "No create request was sent")...)
			w.sendsNothing(w.uid)
			if gone := w.core().destroy(t.Context(), nil); gone.failed() {
				t.Errorf("the destroy is refused too: %q %q", gone.planErrs, gone.applyErrs)
			}
		})
	}
}

// A subscription that the platform turned off can't be turned on again, so a
// takeover would record what the next plan replaces.
func TestATurnedOffWebhookIsNotAdopted(t *testing.T) {
	t.Parallel()
	rows := webhook.Subscriptions{webhook.FromWire(k0rdent.WebhookSubscription{
		Id: new(uuid.MustParse(testSubscriptionID)), Url: new(otherWebhookURL), IsActive: new(false),
	})}
	_, why := webhookToAdopt(rows, webhookWant{id: testSubscriptionID, url: otherWebhookURL})
	containsAll(t, "the refusal", why, "turned it off", "remove `adopt_uid`")
}

// `adopt_uid` can stay after the takeover. A later replacement deletes the
// subscription it names, so the create that follows makes a new one.
func TestAReplacementGoesOnWithoutTheWebhookItDeleted(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]map[string]any{
		"events": {"event_types": []any{"io.k0rdent.cluster.failed.v1"}},
		"url":    {"url": otherWebhookURL},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := adoptableWebhook(t)
			w.applies()
			w.set(change)
			w.p.forget()
			done := w.apply()
			if done.failed() || w.sent() != "delete, create" {
				t.Fatalf("sent %q: %q %q", w.sent(), done.planErrs, done.applyErrs)
			}
			if said := strings.Join(done.planWarns, "\n"); strings.Contains(said, "adopt_uid") {
				t.Errorf("the plan warns about a takeover it doesn't make: %s", said)
			}
		})
	}
	t.Run("tainted", func(t *testing.T) {
		t.Parallel()
		w := start(t, ownership.Webhook, ownership.TaintedRow, ownership.Ready, ownership.UIDProof)
		w.applies()
		if got := w.sent(); got != "delete, create" {
			t.Errorf("sent %q, want a replacement", got)
		}
		w.settled()
	})
}

// A replacement deletes first. If apply can't adopt the subscription whatever
// the URL turns out to be, the plan has to say so and stop that delete.
func TestAMissingWebhookIsRefusedBeforeItsURLIsKnown(t *testing.T) {
	t.Parallel()
	const gone, other = "00000000-0000-4000-8000-00000000aaaa", "00000000-0000-4000-8000-00000000bbbb"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"subscriptions":[{"id":%q,"url":"https://example.test/hook","isActive":true}]}`, other)
	}))
	t.Cleanup(server.Close)
	r := &webhookSubscriptionResource{}
	r.meta = testClusterMeta(t, server.URL, time.Minute)
	for id, blocks := range map[string]bool{gone: true, other: false} {
		var ds diag.Diagnostics
		plan := webhookSubscriptionModel{AdoptUID: types.StringValue(id)}
		plan.URL = types.StringUnknown()
		if _, blocked := r.planWebhookCreate(t.Context(), plan, "", &ds); (blocked != "") != blocks || (len(ds) > 0) != blocks {
			t.Errorf("%s: blocked %q with %v, want blocked %t", id, blocked, ds, blocks)
		}
	}
	var ds diag.Diagnostics
	plan := webhookSubscriptionModel{AdoptUID: types.StringValue(gone)}
	plan.URL = types.StringUnknown()
	if _, blocked := r.planWebhookCreate(t.Context(), plan, gone, &ds); blocked != "" || len(ds) > 0 {
		t.Errorf("the row that the replacement deletes is refused: %q %v", blocked, ds)
	}
}
