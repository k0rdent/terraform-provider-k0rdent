package provider

import (
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

// webhookWant is the subscription a create describes. id is its `adopt_uid`.
type webhookWant struct {
	id, url string
	events  []string
}

// webhookUnavailable returns why no configuration can adopt the subscription,
// or "" if it's listed and active.
func webhookUnavailable(rows webhook.Subscriptions, id string) string {
	live, listed := rows.ByID(id)
	switch {
	case !listed:
		return fmt.Sprintf("Subscription %s isn't in the list. A new subscription can be missing from it for up to a minute, so apply again if this one is new. "+
			"If it's gone, remove `adopt_uid` to create another.", id)
	case live.IsActive != nil && !*live.IsActive:
		return fmt.Sprintf("Subscription %s gets no more events, because the platform turned it off, and it can't be turned on again. "+
			"To create another, remove `adopt_uid`.", id)
	}
	return ""
}

// webhookToAdopt looks up `adopt_uid` in the subscription list. It returns the
// subscription and a reason to refuse adoption, or an empty reason on success.
// Creating a subscription after a failed lookup could produce a duplicate.
func webhookToAdopt(rows webhook.Subscriptions, want webhookWant) (live webhook.Subscription, why string) {
	live, _ = rows.ByID(want.id)
	if why = webhookUnavailable(rows, want.id); why != "" {
		return live, why
	}
	switch {
	case live.Url == nil || *live.Url != want.url:
		return live, fmt.Sprintf("Subscription %s has another `url` than the configuration, and the API can't change it. "+
			"Set `url` to the subscription's own. To create another subscription instead, remove `adopt_uid`.", want.id)
	case len(webhook.Subscriptions{live}.Matching(want.url, want.events)) == 0:
		return live, fmt.Sprintf("Subscription %s has another `event_types` than the configuration, and the API can't change it. The subscription's own is:\n\n%s\n\n"+
			"Set that. To create another subscription instead, remove `adopt_uid`.", want.id, eventTypesLine(live))
	}
	return live, ""
}

func eventTypesLine(live webhook.Subscription) string {
	filter := live.EventTypeFilter()
	if filter == nil {
		return "    No `event_types`. It receives every event."
	}
	quoted := make([]string, len(*filter))
	for i, event := range *filter {
		quoted[i] = fmt.Sprintf("%q", event)
	}
	return "    event_types = [" + strings.Join(quoted, ", ") + "]"
}

const webhookNotAdopted = "The subscription in `adopt_uid` can't be taken over"

func refuseWebhookAdoption(why string, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root(adoptUIDAttribute), webhookNotAdopted, "No create request was sent. "+why)
}

// deletedHere reports whether this apply deleted the subscription, as the
// delete half of a replacement does. Then `adopt_uid` has nothing left to name.
func (r *webhookSubscriptionResource) deletedHere(id string) bool {
	_, gone := r.meta.caches.deletedWebhooks.Load(id)
	return gone
}

// ownRow reports whether this apply deleted the subscription or the current
// walk has seen a row for it that refresh hasn't dropped.
func (r *webhookSubscriptionResource) ownRow(id string) bool {
	_, dropped := r.meta.caches.droppedWebhooks.Load(id)
	return r.deletedHere(id) || !dropped && r.meta.plannedIDs.holds(id)
}
