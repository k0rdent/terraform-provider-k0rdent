package provider

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

const webhookListFresh = 10 * time.Second

func findWebhookSubscription(ctx context.Context, meta *Meta, id string) (webhook.Subscription, bool, diag.Diagnostics) {
	rows, diags := webhookListOf(meta).list(ctx, meta)
	if diags.HasError() {
		return webhook.Subscription{}, false, diags
	}
	row, ok := rows.ByID(id)
	return row, ok, diags
}

func (m *webhookListMemo) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *webhookListMemo) list(ctx context.Context, meta *Meta) (webhook.Subscriptions, diag.Diagnostics) {
	for {
		m.mu.Lock()
		if m.held && m.clock().Sub(m.at) < webhookListFresh {
			rows := slices.Clone(m.rows)
			m.mu.Unlock()
			return rows, nil
		}
		f := m.flight
		if f == nil {
			return m.fetch(ctx, meta)
		}
		m.mu.Unlock()
		select {
		case <-f.done:
			// Another lookup's cancellation or deadline doesn't answer this one.
			if !f.private {
				if f.noToken {
					k0rdent.ReportTokenMiss(ctx)
				}
				return slices.Clone(f.rows), f.diags
			}
		case <-ctx.Done():
			var diags diag.Diagnostics
			diags.AddError("Stopped waiting for the webhook subscription list", ctx.Err().Error())
			return nil, diags
		}
	}
}

// fetch lists for every lookup that joins it. The caller holds m.mu, and fetch releases it.
func (m *webhookListMemo) fetch(ctx context.Context, meta *Meta) (webhook.Subscriptions, diag.Diagnostics) {
	f := &webhookListFlight{done: make(chan struct{})}
	m.flight = f
	writes := m.writes
	m.mu.Unlock()

	listCtx, stopped := k0rdent.WithDeadlineStop(ctx)
	listCtx, noToken := k0rdent.WithTokenMiss(listCtx)
	f.rows, f.diags = listWebhookSubscriptions(listCtx, meta)
	f.private = f.diags.HasError() && (ctx.Err() != nil || stopped())
	if f.noToken = f.diags.HasError() && noToken(); f.noToken {
		k0rdent.ReportTokenMiss(ctx)
	}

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

type webhookScope struct {
	Client struct {
		webhook.Reader
		webhook.Writer
	}
}

func (m *Meta) webhookScope() webhookScope {
	var scope webhookScope
	wire, policy := m.Client.ClientInterface, behavior.RetryPolicy{}
	scope.Client.Reader = webhook.FromClient(wire, policy)
	scope.Client.Writer = webhook.WritesFromClient(wire, policy)
	return scope
}

func listWebhookSubscriptions(ctx context.Context, meta *Meta) (webhook.Subscriptions, diag.Diagnostics) {
	rows, diags := readWebhookSubscriptions(ctx, meta)
	return rows.Identified(), diags
}

func readWebhookSubscriptions(ctx context.Context, meta *Meta) (webhook.Subscriptions, diag.Diagnostics) {
	rows, failed := askWebhookSubscriptions(ctx, meta)
	return rows, failed.diags
}

// Carry the original list diagnostics through the write permit's error return.
type webhookListError struct {
	diags diag.Diagnostics
	// answer is what the list request got, so a destroy can see an outage in it.
	answer error
}

func (e webhookListError) Unwrap() error { return e.answer }

func (e webhookListError) Error() string {
	d := e.diags.Errors()[0]
	return d.Summary() + ": " + d.Detail()
}

// An omitted list could make refresh drop every subscription.
func askWebhookSubscriptions(ctx context.Context, meta *Meta) (webhook.Subscriptions, webhookListError) {
	var failed webhookListError
	got, resp, body, err := sdkResult(meta.webhookScope().Client.ListWebhookSubscriptions(ctx))
	if err != nil || got == nil {
		addAPIError(&failed.diags, "list the webhook subscriptions", resp, body, err)
		failed.answer = err
		if err == nil {
			failed.answer = k0rdent.CheckResponse(resp, body)
		}
		return nil, failed
	}
	if got.Subscriptions == nil {
		failed.diags.AddError("Could not list the webhook subscriptions",
			fmt.Sprintf("listWebhookSubscriptions answered %d without `subscriptions`.", resp.StatusCode))
		return nil, failed
	}
	return got.Subscriptions, failed
}
