package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

type webhookSubscriptionFields struct {
	URL                     types.String `tfsdk:"url"`
	EventTypes              types.Set    `tfsdk:"event_types"`
	SecretVersion           types.Int64  `tfsdk:"secret_version"`
	IsActive                types.Bool   `tfsdk:"is_active"`
	CreatedAt               types.String `tfsdk:"created_at"`
	RotatedAt               types.String `tfsdk:"rotated_at"`
	PreviousSecretExpiresAt types.String `tfsdk:"previous_secret_expires_at"`
	DisabledAt              types.String `tfsdk:"disabled_at"`
}

func webhookSubscriptionFieldsFrom(ctx context.Context, row webhook.Subscription) (webhookSubscriptionFields, diag.Diagnostics) {
	events, diags := stringSetOrNull(ctx, row.EventTypeFilter())
	return webhookSubscriptionFields{
		URL:                     stringOrNull(row.Url),
		EventTypes:              events,
		SecretVersion:           int64OrNull(row.SecretVersion),
		IsActive:                boolOrNull(row.IsActive),
		CreatedAt:               timeOrNull(row.CreatedAt),
		RotatedAt:               timeOrNull(row.RotatedAt),
		PreviousSecretExpiresAt: timeOrNull(row.PreviousSecretExpiresAt),
		DisabledAt:              timeOrNull(row.DisabledAt),
	}, diags
}
