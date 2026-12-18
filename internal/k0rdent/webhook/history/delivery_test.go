package history_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook/history"
)

func TestNewestDeliveriesCountsOnlyConsecutivePagesWithoutProgress(t *testing.T) {
	first := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	second := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	empty := uuid.Nil
	for _, tc := range []struct {
		name       string
		deliveries []uuid.UUID
		incomplete bool
	}{
		{"later deliveries reset the counter", []uuid.UUID{empty, empty, first, empty, empty, second}, false},
		{"duplicate deliveries do not count as progress", []uuid.UUID{first, first, first, first}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			rows, err := history.NewestDeliveries(t.Context(), 2, func(_ context.Context, params k0rdent.ListWebhookDeliveriesParams) (history.WebhookDeliveryPage, error) {
				if calls >= len(tc.deliveries) {
					t.Fatal("requested another delivery page")
				}
				req, err := k0rdent.NewListWebhookDeliveriesRequest("https://example.test", first, &params)
				if err != nil {
					t.Fatal(err)
				}
				query := req.URL.Query()
				if calls == 0 && query.Has("cursor") || calls > 0 && query.Get("cursor") != strconv.Itoa(calls) {
					t.Fatalf("page %d cursor = %q", calls, query.Get("cursor"))
				}
				var page history.WebhookDeliveryPage
				if id := tc.deliveries[calls]; id != uuid.Nil {
					var delivery history.WebhookDelivery
					delivery.Id = id
					page.Deliveries = []history.WebhookDelivery{delivery}
				}
				calls++
				page.NextCursor = new(strconv.Itoa(calls))
				return page, nil
			})
			if calls != len(tc.deliveries) {
				t.Fatalf("fetched %d pages, want %d", calls, len(tc.deliveries))
			}
			if tc.incomplete {
				var stopped *history.Incomplete
				if !errors.As(err, &stopped) || len(rows) != 1 || rows[0].Id != first {
					t.Fatalf("partial deliveries = %+v, %v", rows, err)
				}
			} else if err != nil || len(rows) != 2 || rows[0].Id != first || rows[1].Id != second {
				t.Fatalf("deliveries = %+v, %v", rows, err)
			}
		})
	}
}
