package provider

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

// webhookLookInterval is the pause between two lists after a lost create.
const webhookLookInterval = 2 * time.Second

// lostWebhookCreate is a create whose answer gave no subscription ID.
type lostWebhookCreate struct {
	url    string
	events []string
	before webhook.Subscriptions // listed just before the create was sent
}

// added returns the matching subscriptions that weren't there before the create.
func (l lostWebhookCreate) added(rows webhook.Subscriptions) (found webhook.Subscriptions) {
	for _, row := range rows.Matching(l.url, l.events).Identified() {
		if _, known := l.before.ByID(row.ID()); !known {
			found = append(found, row)
		}
	}
	return found
}

// find lists the subscriptions until a match that wasn't there before the
// create shows up, or createVisibilityWindow is over. A match has the same
// endpoint and the same event types. That doesn't show who made it, because a
// subscription has no name, create token or creator, and another run can make
// the same one. Even after a 201 a single match can be the other run's, if this
// create's own is missing from the list. So the matches are reported and never
// recorded: a later destroy would delete somebody else's subscription.
func (l lostWebhookCreate) find(ctx context.Context, meta *Meta) webhook.Subscriptions {
	pause := min(webhookLookInterval, createVisibilityWindow/4)
	for start := time.Now(); ; {
		rows, d := readWebhookSubscriptions(ctx, meta)
		if d.HasError() {
			return nil
		}
		if found := l.added(rows); len(found) > 0 || time.Since(start) >= createVisibilityWindow {
			return found
		}
		if sleepOrCancel(ctx, pause) != nil {
			return nil
		}
	}
}

// addNewWebhookMatches names the subscriptions that appeared during a create
// that lost its answer.
func addNewWebhookMatches(found webhook.Subscriptions, ds *diag.Diagnostics) {
	lines := webhookAdoptLines(found)
	if len(lines) == 0 {
		return
	}
	ds.AddError("A matching webhook subscription appeared during this create",
		"This apply couldn't confirm that its own create made it, because another run can create the same subscription at the same time. "+
			"Nothing was recorded. If no other run or person created it, add this line to the resource and apply again:\n\n"+
			strings.Join(lines, "\n\nor\n\n")+
			"\n\nWithout `adopt_uid` the next apply creates another subscription, and the endpoint gets each event twice.")
}

// oneWebhookCreate lets one create for an endpoint and event set run at a time
// in this apply. Otherwise two of them can't tell their subscriptions apart
// after a lost answer. The caller has to call done.
func (r *webhookSubscriptionResource) oneWebhookCreate(ctx context.Context, url string, events []string) (done func(), err error) {
	key := strings.Join(append([]string{url}, webhook.EventSet(events)...), "\x00")
	held, _ := r.meta.caches.webhookCreates.LoadOrStore(key, make(chan struct{}, 1))
	turn, ok := held.(chan struct{})
	if !ok {
		return nil, errors.New("the provider couldn't start creating the webhook subscription")
	}
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
