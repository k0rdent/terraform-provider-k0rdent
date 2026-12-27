package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The platform uses the subscription UUID itself as the immutable identity.
// This endpoint only lists subscriptions. Never use the shared memo here.
func (r *webhookSubscriptionResource) webhookPermit(ctx context.Context, state webhookSubscriptionModel) context.Context {
	return withPermit(ctx, func(ctx context.Context) error {
		rows, d := listWebhookSubscriptions(ctx, r.meta)
		if d.HasError() {
			return webhookListError{d}
		}
		if _, ok := rows.ByID(state.ID.ValueString()); !ok {
			return errDeleteTargetGone
		}
		return nil
	})
}

func clearPendingWebhook(ctx context.Context, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(webhookPendingCreateKey.clear(ctx, private)...)
	diags.Append(webhookPendingUntilKey.clear(ctx, private)...)
}

// Either overlap setting drops the parked secret, so the setting isn't read.
func parkedSecretDropped(previousUntil types.String, _ types.Bool, now time.Time) (string, bool) {
	if previousUntil.IsNull() || previousUntil.IsUnknown() {
		return "", false
	}
	until, err := time.Parse(time.RFC3339, previousUntil.ValueString())
	if err != nil || !until.After(now) {
		return "", false
	}
	return previousUntil.ValueString(), true
}
