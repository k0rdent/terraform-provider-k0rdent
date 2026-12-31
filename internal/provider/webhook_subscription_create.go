package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

func (r *webhookSubscriptionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer r.meta.endTakeover(ctx, resp)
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
	done, err := r.oneWebhookCreate(ctx, body.Url, events)
	if err != nil {
		resp.Diagnostics.AddError("The apply stopped before this webhook subscription's turn", "No create request was sent. "+err.Error())
		return
	}
	defer done()
	before, listed := readWebhookSubscriptions(ctx, r.meta)
	resp.Diagnostics.Append(listed...)
	if listed.HasError() {
		resp.Diagnostics.AddWarning("Check the subscription list before retrying",
			"No create request was sent. The provider reads the webhook subscriptions first, so that a lost answer can't lead to two. Apply again when the list can be read.")
		return
	}
	if want := (webhookWant{plan.AdoptUID.ValueString(), body.Url, events}); want.id != "" && !r.deletedHere(want.id) {
		live, why := webhookToAdopt(before, want)
		if why == "" {
			r.takeOver(ctx, plan, live, secret, resp)
			return
		}
		refuseWebhookAdoption(why, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	sending := awaitsCreateAnswer(ctx, "createWebhookSubscription")
	sending = withPermit(sending, afterInitial(true, checkWebhookResend(r, body, before)))
	created, err := managedWrite(sending, func(ctx context.Context) (webhook.CreateReceipt, error) {
		return r.meta.webhookScope().Client.CreateWebhookSubscription(ctx, body)
	})
	webhookListOf(r.meta).forget()
	if err != nil {
		if id := recoverableWebhookID(before, created); id != "" {
			r.recordAcceptedCreate(sending, plan, id, types.StringNull(), resp)
			return
		}
		reportWebhookCreateFailure(&resp.Diagnostics, deref(body.Secret), created, err)
		if webhookMayExist(created) && !createNeverSent(err) {
			addNewWebhookMatches(lostWebhookCreate{body.Url, events, before}.find(ctx, r.meta), &resp.Diagnostics)
		}
		return
	}
	r.recordAcceptedCreate(sending, plan, created.Value.Id.String(), timeOrNull(&created.Value.CreatedAt), resp)
}

func (r *webhookSubscriptionResource) recordAcceptedCreate(ctx context.Context, plan webhookSubscriptionModel, id string, createdAt types.String, resp *resource.CreateResponse) {
	// Recorded before the read, so a failed read doesn't lead to a second create.
	plan = webhookSubscriptionModel{
		ID:              types.StringValue(id),
		SecretWOVersion: plan.SecretWOVersion,
		AdoptUID:        plan.AdoptUID,
		RotationOverlap: plan.RotationOverlap,
		webhookSubscriptionFields: webhookSubscriptionFields{
			URL: plan.URL, EventTypes: plan.EventTypes, CreatedAt: createdAt,
			SecretVersion: types.Int64Value(initialWebhookSecretVersion),
		},
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(webhookPendingCreateKey.set(ctx, resp.Private, id)...)
	resp.Diagnostics.Append(webhookPendingUntilKey.set(ctx, resp.Private, r.webhookDeadline())...)
	if spent := plan.AdoptUID.ValueString(); spent != "" {
		// Create sends nothing while the subscription in `adopt_uid` can still be there.
		resp.Diagnostics.Append(webhookAdoptUIDSpentKey.set(ctx, resp.Private, spent)...)
	}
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
	if webhookMayExist(created) {
		addLostCreateAdvice(diags)
	}
}

// webhookMayExist reports whether a failed create can have made a subscription.
func webhookMayExist(created webhook.CreateReceipt) bool {
	answer := created.Answer.HTTP
	return answer == nil || answer.StatusCode/100 == 2 || answer.StatusCode >= http.StatusInternalServerError
}

func (r *webhookSubscriptionResource) webhookDeadline() time.Time {
	return webhookListOf(r.meta).clock().Add(webhookVisibilityWindow)
}

func addLostCreateAdvice(diags *diag.Diagnostics) {
	diags.AddWarning("The subscription may have been created anyway",
		fmt.Sprintf("The create didn't return a confirmed subscription ID. Before applying again, read the "+
			"`%s` data source with this `url`. If the error lists matching IDs, use them to find those entries. "+
			"Compare `created_at`, `is_active`, and `event_types` with the interrupted create, "+
			"even if only one entry matches. If you can confirm that an entry was created by that attempt, "+
			"take it over with `adopt_uid` set to its `id`, and apply again. "+
			"Otherwise the next apply creates another one. Its plan warns if one with this URL and these event types is there.",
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

// checkWebhookResend stops a second send of the same create if a matching
// subscription appeared since before was listed. The first send can have made
// it. One that was there already is another subscription, and doesn't count.
func checkWebhookResend(r *webhookSubscriptionResource, body k0rdent.CreateWebhookSubscriptionJSONRequestBody, before webhook.Subscriptions) writePermit {
	return func(ctx context.Context) error {
		rows, d := readWebhookSubscriptions(ctx, r.meta)
		if d.HasError() {
			return errMissingProof
		}
		for _, row := range rows.Matching(body.Url, derefOrNil(body.EventTypes)) {
			if _, known := before.ByID(row.ID()); !known {
				return errMissingProof
			}
		}
		return nil
	}
}
