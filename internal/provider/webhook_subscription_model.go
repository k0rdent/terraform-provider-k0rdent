package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

type webhookSubscriptionResource struct{ resourceConfig }

const (
	webhookVisibilityWindow     = time.Minute
	initialWebhookSecretVersion = 1
)

var (
	webhookPendingCreateKey = privateKey[string]{"webhook_pending_create", "the pending webhook create"}
	webhookPendingUntilKey  = privateKey[time.Time]{"webhook_pending_until", "the webhook visibility deadline"}
)

type webhookSubscriptionModel struct {
	webhookSubscriptionFields

	ID              types.String `tfsdk:"id"`
	SecretWO        types.String `tfsdk:"secret_wo"`
	AdoptUID        types.String `tfsdk:"adopt_uid"`
	SecretWOVersion types.Int64  `tfsdk:"secret_wo_version"`
	RotationOverlap types.Bool   `tfsdk:"rotation_overlap"`
}

func addWebhookWriteError(diags *diag.Diagnostics, secret string, action apiCall, answer behavior.Response, err error) {
	if failed, ok := err.(webhookListError); ok {
		addDiagnosticsHiding(diags, secret, failed.diags)
		return
	}
	resp, body, err := sdkHTTPResult(answer, err)
	addDiagnosticsHiding(diags, secret, apiErrorDiagnostics(action, resp, body, err))
}

func (r *webhookSubscriptionResource) read(ctx context.Context, held webhookSubscriptionModel, diags *diag.Diagnostics) (webhookSubscriptionModel, bool) {
	row, found, d := findWebhookSubscription(ctx, r.meta, held.ID.ValueString())
	diags.Append(d...)
	if d.HasError() || !found {
		return webhookSubscriptionModel{}, false
	}
	out, d := observedWebhookSubscriptionState(ctx, row, held)
	diags.Append(d...)
	return out, true
}

// Carry the original list diagnostics through the write permit's error return.
type webhookListError struct{ diags diag.Diagnostics }

func (e webhookListError) Error() string {
	d := e.diags.Errors()[0]
	return d.Summary() + ": " + d.Detail()
}

func observedWebhookSubscriptionState(ctx context.Context, row webhook.Subscription, prior webhookSubscriptionModel) (webhookSubscriptionModel, diag.Diagnostics) {
	fields, diags := webhookSubscriptionFieldsFrom(ctx, row)
	out := webhookSubscriptionModel{
		ID:                        types.StringValue(row.ID()),
		SecretWO:                  types.StringNull(),
		SecretWOVersion:           prior.SecretWOVersion,
		AdoptUID:                  prior.AdoptUID,
		RotationOverlap:           prior.RotationOverlap,
		webhookSubscriptionFields: fields,
	}
	if out.RotationOverlap.IsNull() {
		// An import has no configuration yet. The schema's default keeps the plan after it empty.
		out.RotationOverlap = types.BoolValue(true)
	}
	if out.CreatedAt.IsNull() {
		out.CreatedAt = prior.CreatedAt
	}
	return out, diags
}

func hasInitialWebhookSecret(fields webhookSubscriptionFields) bool {
	return fields.SecretVersion.Equal(types.Int64Value(initialWebhookSecretVersion)) &&
		fields.RotatedAt.IsNull() && fields.PreviousSecretExpiresAt.IsNull()
}
