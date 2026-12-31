// Package webhook contains shared webhook subscription models.
package webhook

import (
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type subscriptionFields k0rdent.WebhookSubscription

// Subscription is a webhook subscription with its counters widened to int64.
// Fields carried over from the wire type hold the URL, event types, identity
// and ownership the API reported.
type Subscription struct {
	subscriptionFields

	// ConsecutiveFailures counts terminal delivery failures since the last success.
	ConsecutiveFailures *int64 `json:"consecutive_failures,omitempty"`
	SecretVersion       *int64 `json:"secret_version,omitempty"`
}

// ID returns the canonical UUID, or an empty string when the server omits it.
func (s Subscription) ID() string {
	if s.Id == nil {
		return ""
	}
	return s.Id.String()
}

// EventTypeFilter returns nil when the subscription receives every event.
func (s Subscription) EventTypeFilter() *[]string {
	if s.EventTypes == nil || len(*s.EventTypes) == 0 {
		return nil
	}
	return s.EventTypes
}

// Subscriptions is a list of subscriptions as one page returned them.
type Subscriptions []Subscription

// Identified returns the rows that carry an ID, in their original order. A list
// with no ID-less rows is returned as is, otherwise a filtered copy is returned
// and the receiver is left untouched.
func (rows Subscriptions) Identified() Subscriptions {
	missingID := func(row Subscription) bool { return row.Id == nil }
	if slices.ContainsFunc(rows, missingID) {
		return slices.DeleteFunc(slices.Clone(rows), missingID)
	}
	return rows
}

// ByID returns the first subscription with the canonical UUID.
func (rows Subscriptions) ByID(id string) (Subscription, bool) {
	if id == "" {
		return Subscription{}, false
	}
	for _, row := range rows {
		if row.ID() == id {
			return row, true
		}
	}
	return Subscription{}, false
}

// Matching returns rows with the exact endpoint and event set. An empty
// or omitted filter selects every event.
func (rows Subscriptions) Matching(endpoint string, events []string) Subscriptions {
	want := EventSet(events)
	var matches Subscriptions
	for _, row := range rows {
		if row.Url == nil || *row.Url != endpoint {
			continue
		}
		var filter []string
		if row.EventTypes != nil {
			filter = *row.EventTypes
		}
		if slices.Equal(EventSet(filter), want) {
			matches = append(matches, row)
		}
	}
	return matches
}

// EventSet returns the event types sorted and without repeats.
func EventSet(events []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(events)))
}

type subscriptionPageFields k0rdent.WebhookSubscriptionPage

// SubscriptionPage is one page of subscriptions as the server returned it.
type SubscriptionPage struct {
	subscriptionPageFields
	Subscriptions Subscriptions `json:"subscriptions"`
}
