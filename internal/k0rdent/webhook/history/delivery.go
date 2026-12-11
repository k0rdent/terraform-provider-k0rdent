// Package history reads a bounded webhook delivery history.
package history

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type deliveryFields k0rdent.WebhookDelivery

// WebhookDelivery is one recorded delivery attempt set for a subscription, with
// the number of sends it took. Fields carried over from the wire type hold the
// identity and timestamps.
type WebhookDelivery struct {
	deliveryFields

	// Attempts counts the sends recorded for this notification.
	Attempts int64 `json:"attempts"`
}

type deliveryPageFields k0rdent.WebhookDeliveryPage

// WebhookDeliveryPage is one page of deliveries together with the cursor that
// continues the history.
type WebhookDeliveryPage struct {
	deliveryPageFields
	Deliveries []WebhookDelivery `json:"deliveries"`
}

const (
	deliveryPageSize       = 200
	deliveryNoProgressRuns = 3
)

// Incomplete reports a history read that returned partial results. The message
// says why the walk stopped, such as a stalled or repeated cursor.
type Incomplete struct {
	reason string
}

// Error returns the reason the walk stopped early.
func (e *Incomplete) Error() string { return e.reason }

// NewestDeliveries keeps partial results when a cursor stalls. A failed page yields no deliveries. A zero limit skips the request.
func NewestDeliveries(ctx context.Context, limit int, fetch func(context.Context, k0rdent.ListWebhookDeliveriesParams) (WebhookDeliveryPage, error)) ([]WebhookDelivery, error) {
	var (
		rows        []WebhookDelivery
		cursor      *string
		seenCursors = map[string]bool{}
		seen        = map[uuid.UUID]bool{}
		noProgress  int
	)
	for len(rows) < limit {
		size := min(deliveryPageSize, limit-len(rows))
		page, err := fetch(ctx, k0rdent.ListWebhookDeliveriesParams{Limit: &size, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		before := len(rows)
		rows = appendNewDeliveries(rows, page.Deliveries, seen, limit)
		if len(rows) == limit || page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		if len(rows) == before {
			noProgress++
		} else {
			noProgress = 0
		}
		if noProgress >= deliveryNoProgressRuns {
			return rows, &Incomplete{reason: fmt.Sprintf("The platform returned %d consecutive pages with no new deliveries", deliveryNoProgressRuns)}
		}
		if seenCursors[*page.NextCursor] {
			return rows, &Incomplete{reason: "The platform repeated a cursor"}
		}
		seenCursors[*page.NextCursor] = true
		cursor = page.NextCursor
	}
	return rows, nil
}

func appendNewDeliveries(rows, page []WebhookDelivery, seen map[uuid.UUID]bool, limit int) []WebhookDelivery {
	for _, delivery := range page {
		if seen[delivery.Id] {
			continue
		}
		seen[delivery.Id] = true
		rows = append(rows, delivery)
		if len(rows) == limit {
			break
		}
	}
	return rows
}
