package provider

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

func (r *webhookSubscriptionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	plan := decodeModel[webhookSubscriptionModel](ctx, req.Plan.Get, &resp.Diagnostics)
	// A write-only value is null in the plan. Only the configuration has it.
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameSecretWO), &secret)...)
	k0rdent.RegisterDiagnosticSecret(secret.ValueString())
	body := k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: plan.URL.ValueString(), Secret: optionalString(secret)}
	if !plan.EventTypes.IsNull() {
		body.EventTypes = &[]string{}
		resp.Diagnostics.Append(plan.EventTypes.ElementsAs(ctx, body.EventTypes, false)...)
	}
	if secret.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root(nameSecretWO), webhookUnsignedSummary, "No create request was sent. "+webhookUnsignedAdvice)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	events := derefOrNil(body.EventTypes)
	before, listed := readWebhookSubscriptions(ctx, r.meta)
	resp.Diagnostics.Append(listed...)
	if listed.HasError() {
		resp.Diagnostics.AddWarning("Check the subscription list before retrying",
			"No create request was sent. Read access to the webhook subscriptions is required to check for duplicates. Apply again when the list can be read.")
		return
	}
	twins := slices.DeleteFunc(before.Matching(body.Url, events), func(row webhook.Subscription) bool {
		return row.IsActive != nil && !*row.IsActive
	})
	if len(twins) > 0 {
		refuseMatchingWebhook(twins, &resp.Diagnostics)
		return
	}

	ctx = awaitsCreateAnswer(ctx, "createWebhookSubscription")
	ctx = withPermit(ctx, afterInitial(true, checkWebhookCreate(r, body)))
	created, err := managedWrite(ctx, func(ctx context.Context) (webhook.CreateReceipt, error) {
		return r.meta.webhookScope().Client.CreateWebhookSubscription(ctx, body)
	})
	webhookListOf(r.meta).forget()
	if err != nil {
		if id := recoverableWebhookID(before, created); id != "" {
			r.recordAcceptedCreate(ctx, plan, id, types.StringNull(), resp)
		} else {
			reportWebhookCreateFailure(&resp.Diagnostics, deref(body.Secret), created, err)
		}
		return
	}
	r.recordAcceptedCreate(ctx, plan, created.Value.Id.String(), timeOrNull(&created.Value.CreatedAt), resp)
}

func (r *webhookSubscriptionResource) recordAcceptedCreate(ctx context.Context, plan webhookSubscriptionModel, id string, createdAt types.String, resp *resource.CreateResponse) {
	// Recorded before the read, so a failed read doesn't lead to a second create.
	plan = webhookSubscriptionModel{
		ID:              types.StringValue(id),
		SecretWOVersion: plan.SecretWOVersion,
		RotationOverlap: plan.RotationOverlap,
		webhookSubscriptionFields: webhookSubscriptionFields{
			URL: plan.URL, EventTypes: plan.EventTypes, CreatedAt: createdAt,
			SecretVersion: types.Int64Value(initialWebhookSecretVersion),
		},
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(webhookPendingCreateKey.set(ctx, resp.Private, id)...)
	resp.Diagnostics.Append(webhookPendingUntilKey.set(ctx, resp.Private, r.webhookDeadline())...)
	if r.settleAcceptedCreate(ctx, plan, resp.State.Set, &resp.Diagnostics, id) {
		clearPendingWebhook(ctx, resp.Private, &resp.Diagnostics)
	}
}

func recoverableWebhookID(before webhook.Subscriptions, created webhook.CreateReceipt) string {
	id, httpAnswer := created.RecoveryID, created.Answer.HTTP
	if _, existed := before.ByID(id); !existed && httpAnswer != nil && httpAnswer.StatusCode/100 == 2 {
		return id
	}
	return ""
}

func reportWebhookCreateFailure(diags *diag.Diagnostics, secret string, created webhook.CreateReceipt, err error) {
	answer := created.Answer
	addWebhookWriteError(diags, secret, "create the webhook subscription", answer, err)
	if answer.HTTP == nil || answer.HTTP.StatusCode/100 == 2 || answer.HTTP.StatusCode >= http.StatusInternalServerError {
		addLostCreateAdvice(diags)
	}
}

func hasInitialWebhookSecret(fields webhookSubscriptionFields) bool {
	return fields.SecretVersion.Equal(types.Int64Value(initialWebhookSecretVersion)) &&
		fields.RotatedAt.IsNull() && fields.PreviousSecretExpiresAt.IsNull()
}

func (r *webhookSubscriptionResource) webhookDeadline() time.Time {
	return webhookListOf(r.meta).clock().Add(webhookVisibilityWindow)
}

func clearPendingWebhook(ctx context.Context, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(webhookPendingCreateKey.clear(ctx, private)...)
	diags.Append(webhookPendingUntilKey.clear(ctx, private)...)
}

func refuseMatchingWebhook(rows webhook.Subscriptions, diags *diag.Diagnostics) {
	var ids []string
	for _, row := range rows {
		if row.Id != nil {
			ids = append(ids, row.Id.String())
		}
	}
	matches := "The subscription list omitted the matching UUID. Ask the platform operator for it."
	if len(ids) > 0 {
		slices.Sort(ids)
		matches = "Matching subscription IDs: " + strings.Join(ids, ", ") + "."
	}
	diags.AddAttributeError(path.Root("url"), "A webhook subscription already has this URL and event types",
		"No create request was sent. "+matches+"\n\n"+
			"Terraform sends the create request without the replaced ID, so the provider cannot tell a "+
			"`create_before_destroy` replacement from a leftover subscription. If you are replacing "+
			"a subscription Terraform already manages, remove `create_before_destroy` to delete it first. "+
			"Expect deliveries to pause for a few seconds. To overlap both subscriptions, make `url` "+
			"distinct, for example by adding `?rev=2`.\n\n"+
			"If the matching subscription is outside Terraform state, confirm it belongs to this "+
			"configuration before using `terraform import <address> <subscription-id>`. "+
			"To create a second subscription, change `url` or `event_types`.")
}

func addLostCreateAdvice(diags *diag.Diagnostics) {
	diags.AddWarning("The subscription may have been created anyway",
		fmt.Sprintf("When a create fails this way the platform may still have made the subscription, and "+
			"there's no id to look it up by. Before applying again, read the `%s` data source with this `url`. "+
			"Compare `created_at`, `is_active`, and `event_types` with the interrupted create, "+
			"even if only one entry matches. Import only an entry you can confirm was created by that attempt. "+
			"The next apply checks for the same URL and event types before it sends another create request.",
			ResourceName(webhookSubscriptionsDataSourceSuffix)))
}

// settleAcceptedCreate keeps an accepted subscription untainted while its readback is inconclusive.
func (r *webhookSubscriptionResource) settleAcceptedCreate(ctx context.Context, written webhookSubscriptionModel,
	set func(context.Context, any) diag.Diagnostics, diags *diag.Diagnostics, id string) bool {
	var readDiags diag.Diagnostics
	out, found := r.read(ctx, written, &readDiags)
	if readDiags.HasError() {
		for _, d := range readDiags.Errors() {
			diags.AddWarning("The new webhook subscription could not be read back",
				redactDiagnosticText(d.Summary()+": "+d.Detail())+
					" The accepted id is kept in pending state so the next refresh looks again.")
		}
		return false
	}
	if !found {
		diags.AddWarning("The new webhook subscription isn't listed",
			fmt.Sprintf("createWebhookSubscription answered %s, and the list of subscriptions read straight "+
				"after doesn't have it. It's kept in pending state so the next refresh looks again.", id))
		return false
	}
	if !hasInitialWebhookSecret(out.webhookSubscriptionFields) {
		diags.AddError("The new webhook subscription did not read back with its initial secret",
			"The accepted id is kept in pending state. Refresh it before retrying.")
		return false
	}
	diags.Append(set(ctx, &out)...)
	return !diags.HasError()
}

func checkWebhookCreate(r *webhookSubscriptionResource, body k0rdent.CreateWebhookSubscriptionJSONRequestBody) writePermit {
	return func(ctx context.Context) error {
		rows, d := readWebhookSubscriptions(ctx, r.meta)
		if d.HasError() || len(rows.Matching(body.Url, derefOrNil(body.EventTypes))) != 0 {
			return errMissingProof
		}
		return nil
	}
}
