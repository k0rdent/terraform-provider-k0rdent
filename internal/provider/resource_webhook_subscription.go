package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

var (
	_ resource.Resource                 = (*webhookSubscriptionResource)(nil)
	_ resource.ResourceWithConfigure    = (*webhookSubscriptionResource)(nil)
	_ resource.ResourceWithImportState  = (*webhookSubscriptionResource)(nil)
	_ resource.ResourceWithIdentity     = (*webhookSubscriptionResource)(nil)
	_ resource.ResourceWithUpgradeState = (*webhookSubscriptionResource)(nil)

	_ resource.ResourceWithConfigValidators = (*webhookSubscriptionResource)(nil)
	_ resource.ResourceWithModifyPlan       = (*webhookSubscriptionResource)(nil)
)

func newWebhookSubscriptionResource() resource.Resource { return &webhookSubscriptionResource{} }

func (r *webhookSubscriptionResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(webhookSubscriptionResourceSuffix)
}

func (r *webhookSubscriptionResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[webhookSubscriptionResourceSuffix].upgraders()
}

func (r *webhookSubscriptionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	prior := decodeModel[webhookSubscriptionModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	memo := webhookListOf(r.meta)
	pending, marked := webhookPendingCreateKey.get(ctx, req.Private)
	until, timed := webhookPendingUntilKey.get(ctx, req.Private)
	pendingMatch := marked && pending == prior.ID.ValueString()
	expired := pendingMatch && timed && !memo.clock().Before(until)
	if expired {
		memo.forget()
	}
	out, found := r.read(ctx, prior, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		switch {
		case pendingMatch && !timed:
			resp.Diagnostics.Append(webhookPendingUntilKey.set(ctx, resp.Private, r.webhookDeadline())...)
		case !pendingMatch || expired:
			clearPendingWebhook(ctx, resp.Private, &resp.Diagnostics)
			resp.State.RemoveResource(ctx)
		}
		return
	}
	clearPendingWebhook(ctx, resp.Private, &resp.Diagnostics)
	if rotatedElsewhere(prior.SecretVersion, out.SecretVersion) && !out.SecretWOVersion.IsNull() {
		out.SecretWOVersion = types.Int64Null()
		resp.Diagnostics.AddWarning("The signing secret was rotated outside Terraform",
			fmt.Sprintf("Subscription %s is at secret_version %d, and state last held %d. The next apply "+
				"rotates it back to `secret_wo`.", out.ID.ValueString(), out.SecretVersion.ValueInt64(),
				prior.SecretVersion.ValueInt64()))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}

func (r *webhookSubscriptionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	plan, state := decodeChange[webhookSubscriptionModel](ctx, req.Plan, req.State, &resp.Diagnostics)
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameSecretWO), &secret)...)
	k0rdent.RegisterDiagnosticSecret(secret.ValueString())
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	rotate := rotates(state.SecretWOVersion, plan.SecretWOVersion)
	state.SecretWOVersion, state.RotationOverlap = plan.SecretWOVersion, plan.RotationOverlap

	if rotate {
		subscription, err := uuid.Parse(id)
		if err != nil {
			resp.Diagnostics.AddError("The subscription's id isn't a UUID",
				fmt.Sprintf("State holds %q, and the platform names a subscription by UUID.", id))
			return
		}
		overlap := state.RotationOverlap.ValueBool()
		body := k0rdent.RotateWebhookSubscriptionSecretJSONRequestBody{Secret: optionalString(secret), Overlap: &overlap}
		ctx = r.webhookPermit(ctx, state)
		rotated, err := managedWrite(ctx, func(ctx context.Context) (webhook.RotationReceipt, error) {
			return r.meta.webhookScope().Client.RotateWebhookSubscriptionSecret(ctx, subscription, &body)
		})
		webhookListOf(r.meta).forget()
		answer := rotated.Answer
		switch {
		case rotated.IdentityMismatch:
			detail := "The platform returned a reply for a different subscription. Check the intended subscription before applying again." +
				errorRequestIDs(err)
			addDiagnosticHiding(&resp.Diagnostics, secret.ValueString(), "Could not rotate the webhook subscription's secret", detail, diag.SeverityError)
			return
		case err != nil && (answer.HTTP == nil || answer.HTTP.StatusCode/100 != 2):
			addWebhookWriteError(&resp.Diagnostics, secret.ValueString(), "rotate the webhook subscription's secret", answer, err)
			return
		}
		// Recorded before the read: a second rotation would push the receivers' secret out of the overlap.
		// An undecoded answer leaves secret_version null, or the next refresh reads a rotation made elsewhere.
		if err == nil {
			state.SecretVersion = types.Int64Value(rotated.Value.SecretVersion)
			state.RotatedAt = timeOrNull(&rotated.Value.RotatedAt)
			state.PreviousSecretExpiresAt = timeOrNull(rotated.Value.PreviousSecretExpiresAt)
		} else {
			state.SecretVersion, state.RotatedAt, state.PreviousSecretExpiresAt =
				types.Int64Null(), types.StringNull(), types.StringNull()
			resp.Diagnostics.AddWarning("The rotation's answer couldn't be read",
				fmt.Sprintf("The platform accepted the rotation with %d, and its body didn't decode, so the "+
					"new secret_version is read back from the subscription list instead.", answer.HTTP.StatusCode))
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}
	// Store what the list holds after the write.
	out, found := r.read(ctx, state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("The webhook subscription disappeared during the update",
			fmt.Sprintf("The list of subscriptions read after the change doesn't have %q.", id))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}

func rotatedElsewhere(prior, now types.Int64) bool {
	return !prior.IsNull() && !prior.IsUnknown() && !now.IsNull() && now.ValueInt64() > prior.ValueInt64()
}

func (r *webhookSubscriptionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	state := decodeModel[webhookSubscriptionModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if missing, _ := webhookWithoutSecretKey.get(ctx, req.Private); missing {
		resp.Diagnostics.AddError(webhookUnsignedSummary, "This replacement would delete the subscription, and then its create would fail. "+
			"No delete was sent. "+webhookUnsignedAdvice+" To delete the subscription, run `terraform destroy`.")
		return
	}
	subscription, err := uuid.Parse(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("The subscription's id isn't a UUID",
			fmt.Sprintf("State holds %q, and the platform names a subscription by UUID.", state.ID.ValueString()))
		return
	}
	path, err := deleteRequestPath(k0rdent.NewDeleteWebhookSubscriptionRequest(deleteRequestOrigin(r.meta.Endpoint), subscription))
	if err != nil {
		addAPIError(&resp.Diagnostics, "delete the webhook subscription", nil, nil, err)
		return
	}
	ctx = watchDeleteAnswers(ctx, path)
	ctx = r.webhookPermit(ctx, state)
	answer, err := managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
		return r.meta.webhookScope().Client.DeleteWebhookSubscription(ctx, subscription)
	})
	webhookListOf(r.meta).forget()
	if answer.HTTP != nil && (answer.HTTP.StatusCode == http.StatusNoContent || isNotFound(answer.HTTP, answer.Body)) {
		return
	}
	httpResp, body, deleteErr := sdkHTTPResult(answer, err)
	reportDeleteAnswer(ctx, &resp.Diagnostics, "webhook subscription", plainDeleteAnswer(httpResp, body, deleteErr), func() {
		addWebhookWriteError(&resp.Diagnostics, "", "delete the webhook subscription", answer, err)
	})
}

func (r *webhookSubscriptionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	raw := req.ID
	if raw == "" && req.Identity != nil && !req.Identity.Raw.IsNull() {
		var id types.String
		resp.Diagnostics.Append(req.Identity.GetAttribute(ctx, path.Root("id"), &id)...)
		raw = id.ValueString()
	}
	if !canonicalUUID.MatchString(raw) {
		resp.Diagnostics.AddError("The import id is not in the expected form",
			fmt.Sprintf("Importing a %s needs the subscription's id, a lower-case UUID, and %q isn't one. "+
				"The `%s` data source lists the subscriptions and their ids.",
				ResourceName(webhookSubscriptionResourceSuffix), raw, ResourceName(webhookSubscriptionsDataSourceSuffix)))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), raw)...)
}

func (r *webhookSubscriptionResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{Attributes: map[string]identityschema.Attribute{
		"id": identityschema.StringAttribute{
			RequiredForImport: true,
			Description:       "The subscription's id, a UUID.",
		},
	}}
}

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
