package provider

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const webhookListFresh = 10 * time.Second

func (m *webhookListMemo) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *webhookListMemo) list(ctx context.Context, meta *Meta) ([]k0rdent.WebhookSubscription, diag.Diagnostics) {
	m.mu.Lock()
	if m.held && m.clock().Sub(m.at) < webhookListFresh {
		rows := slices.Clone(m.rows)
		m.mu.Unlock()
		return rows, nil
	}
	if f := m.flight; f != nil {
		m.mu.Unlock()
		select {
		case <-f.done:
			return slices.Clone(f.rows), f.diags
		case <-ctx.Done():
			var diags diag.Diagnostics
			diags.AddError("Stopped waiting for the webhook subscription list", ctx.Err().Error())
			return nil, diags
		}
	}
	f := &webhookListFlight{done: make(chan struct{})}
	m.flight = f
	writes := m.writes
	m.mu.Unlock()

	f.rows, f.diags = listWebhookSubscriptions(ctx, meta)

	m.mu.Lock()
	if m.flight == f {
		m.flight = nil
	}
	if !f.diags.HasError() && m.writes == writes {
		m.rows, m.at, m.held = f.rows, m.clock(), true
	}
	m.mu.Unlock()
	close(f.done)
	return slices.Clone(f.rows), f.diags
}

// Invalidate even after a failed response because the write may have taken effect.
func (m *webhookListMemo) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows, m.held, m.flight = nil, false, nil
	m.writes++
}

func webhookListOf(m *Meta) *webhookListMemo { return &m.caches.webhookList }

// An omitted list could make refresh drop every subscription.
func listWebhookSubscriptions(ctx context.Context, meta *Meta) ([]k0rdent.WebhookSubscription, diag.Diagnostics) {
	var diags diag.Diagnostics
	got, err := meta.Client.ListWebhookSubscriptionsWithResponse(ctx)
	if err != nil {
		addAPIError(&diags, "list the webhook subscriptions", nil, nil, err)
		return nil, diags
	}
	if got.JSON200 == nil {
		addAPIError(&diags, "list the webhook subscriptions", got.HTTPResponse, got.Body, nil)
		return nil, diags
	}
	if got.JSON200.Subscriptions == nil {
		diags.AddError("Could not list the webhook subscriptions",
			fmt.Sprintf("listWebhookSubscriptions answered %d without `subscriptions`.", got.StatusCode()))
		return nil, diags
	}
	rows := slices.DeleteFunc(got.JSON200.Subscriptions, func(s k0rdent.WebhookSubscription) bool { return s.Id == nil })
	return rows, diags
}
