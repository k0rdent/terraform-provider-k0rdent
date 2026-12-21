package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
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

type webhookSubscriptionResource struct{ meta *Meta }

const webhookVisibilityWindow = time.Minute

var (
	webhookPendingCreateKey = privateKey[string]{"webhook_pending_create", "the pending webhook create"}
	webhookPendingUntilKey  = privateKey[time.Time]{"webhook_pending_until", "the webhook visibility deadline"}
)

type webhookSubscriptionModel struct {
	webhookSubscriptionFields

	ID              types.String `tfsdk:"id"`
	SecretWO        types.String `tfsdk:"secret_wo"`
	SecretWOVersion types.Int64  `tfsdk:"secret_wo_version"`
	RotationOverlap types.Bool   `tfsdk:"rotation_overlap"`
}

func (r *webhookSubscriptionResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(webhookSubscriptionResourceSuffix)
}

func (r *webhookSubscriptionResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[webhookSubscriptionResourceSuffix].upgraders()
}

func (r *webhookSubscriptionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *webhookSubscriptionResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.RequiredTogether(path.MatchRoot("secret_wo"), path.MatchRoot("secret_wo_version")),
	}
}

func (r *webhookSubscriptionResource) webhookDeadline() time.Time {
	return webhookListOf(r.meta).clock().Add(webhookVisibilityWindow)
}

func clearPendingWebhook(ctx context.Context, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(webhookPendingCreateKey.clear(ctx, private)...)
	diags.Append(webhookPendingUntilKey.clear(ctx, private)...)
}

func addLostCreateAdvice(diags *diag.Diagnostics) {
	diags.AddWarning("The subscription may have been created anyway",
		fmt.Sprintf("When a create fails this way the platform may still have made the subscription, and "+
			"there's no id to look it up by. Before applying again, read the `%s` data source with this `url`. "+
			"Compare `created_at`, `is_active`, and `event_types` with the interrupted create, "+
			"even if only one entry matches. Import only an entry you can confirm was created by that attempt. "+
			"Applying again before you confirm what happened can create a duplicate subscription.",
			ResourceName(webhookSubscriptionsDataSourceSuffix)))
}

func (r *webhookSubscriptionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	var prior webhookSubscriptionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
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
	var plan, state webhookSubscriptionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("secret_wo"), &secret)...)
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
		rotated, err := r.meta.webhookScope().Client.RotateWebhookSubscriptionSecret(ctx, subscription, &body)
		webhookListOf(r.meta).forget()
		answer := rotated.Answer
		switch {
		case rotated.IdentityMismatch:
			detail := "The platform returned a reply for a different subscription. Check the intended subscription before applying again." +
				requestIDLine(requestIDIn(err))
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
	r.settle(ctx, state, resp.State.Set, &resp.Diagnostics, "The webhook subscription disappeared during the update",
		fmt.Sprintf("The list of subscriptions read after the change doesn't have %q.", id))
}

func rotatedElsewhere(prior, now types.Int64) bool {
	return !prior.IsNull() && !prior.IsUnknown() && !now.IsNull() && now.ValueInt64() > prior.ValueInt64()
}

func (r *webhookSubscriptionResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var plan, state webhookSubscriptionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("secret_wo"), &secret)...)
	k0rdent.RegisterDiagnosticSecret(secret.ValueString())
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.SecretWOVersion.IsUnknown() && secret.IsNull() {
		// RequiredTogether can't see a version that's unknown at plan.
		resp.Diagnostics.AddAttributeError(path.Root("secret_wo_version"),
			"secret_wo_version needs secret_wo",
			"This configuration sets `secret_wo_version` and leaves `secret_wo` unset. Set both, or remove both.")
		return
	}
	inState := !req.State.Raw.IsNull()
	if inState {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !inState || !plan.URL.Equal(state.URL) || !plan.EventTypes.Equal(state.EventTypes) {
		if secret.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("secret_wo"), "A new subscription needs a signing secret",
				"Set `secret_wo` and `secret_wo_version`. Without them the platform generates a secret and "+
					"answers it once, and this provider keeps no secret in state, so nobody could read it: a "+
					"receiver that verifies signatures would refuse every delivery, and the platform "+
					"dead-letters a refused delivery at once. `secret_wo` is write-only, which needs "+
					"Terraform 1.11 or later. A subscription made some other way can be imported without one.")
		}
		return
	}
	if state.IsActive.Equal(types.BoolValue(false)) {
		r.replaceDisabled(ctx, state, secret, resp)
		return
	}
	if !rotates(state.SecretWOVersion, plan.SecretWOVersion) {
		return
	}
	if until, ok := parkedSecretDropped(state.PreviousSecretExpiresAt, plan.RotationOverlap, time.Now()); ok {
		resp.Diagnostics.AddAttributeWarning(path.Root("secret_wo_version"),
			"This rotation drops the secret the last one parked",
			fmt.Sprintf("The last rotation's overlap is open until %s, and the platform keeps only the most "+
				"recent previous secret. Rotating now replaces it, so receivers still on the secret from "+
				"before the last rotation start refusing deliveries at once. Wait until then if any are.", until))
	}
}

// is_active is planned unknown because Terraform ignores RequiresReplace on an unchanged attribute.
func (r *webhookSubscriptionResource) replaceDisabled(ctx context.Context, state webhookSubscriptionModel, secret types.String, resp *resource.ModifyPlanResponse) {
	id := state.ID.ValueString()
	history := fmt.Sprintf("Its delivery history goes with it, so read the `%s` data source first to keep "+
		"the failures that turned it off.", ResourceName(webhookDeliveriesDataSourceSuffix))
	if secret.IsNull() {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameIsActive), "The platform turned this subscription off",
			fmt.Sprintf("Subscription %s gets no more events. The platform turned it off because "+
				"deliveries to your `url` kept failing, and it can't be turned back on. Replacing it needs a "+
				"signing secret, and this configuration sets no `secret_wo`, so nothing is planned. Set "+
				"`secret_wo` and `secret_wo_version`, and the next plan replaces it under a new id. %s",
				id, history))
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameIsActive), types.BoolUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, path.Root(nameIsActive))
	resp.Diagnostics.AddAttributeWarning(path.Root(nameIsActive), "The platform turned this subscription off, so it's replaced",
		fmt.Sprintf("Subscription %s gets no more events. The platform turned it off because deliveries "+
			"to your `url` kept failing, and a subscription it turned off can only be deleted and created "+
			"again. Applying this plan does that, so the subscription gets a new id. Fix the server that "+
			"receives the events first, or the new subscription gets turned off too. %s", id, history))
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

func rotates(prior, planned types.Int64) bool {
	return !planned.IsNull() && !planned.IsUnknown() && !planned.Equal(prior)
}

func (r *webhookSubscriptionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state webhookSubscriptionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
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
	answer, err := r.meta.webhookScope().Client.DeleteWebhookSubscription(ctx, subscription)
	webhookListOf(r.meta).forget()
	if answer.HTTP != nil && (answer.HTTP.StatusCode == http.StatusNoContent || isNotFound(answer.HTTP, answer.Body)) {
		return
	}
	httpResp, body, deleteErr := sdkHTTPResult(answer, err)
	reportDeleteAnswer(ctx, &resp.Diagnostics, "webhook subscription", plainDeleteAnswer(httpResp, body, deleteErr), func() {
		addWebhookWriteError(&resp.Diagnostics, "", "delete the webhook subscription", answer, err)
	})
}

func addWebhookWriteError(diags *diag.Diagnostics, secret string, action apiCall, answer behavior.Response, err error) {
	resp, body, err := sdkHTTPResult(answer, err)
	addAPIErrorHiding(diags, secret, action, resp, body, err)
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
	diags.Append(set(ctx, &out)...)
	return !diags.HasError()
}

// settle stores what the list holds after a write. missing and detail are the error when it isn't listed.
func (r *webhookSubscriptionResource) settle(ctx context.Context, written webhookSubscriptionModel, set func(context.Context, any) diag.Diagnostics, diags *diag.Diagnostics, missing, detail string) {
	out, found := r.read(ctx, written, diags)
	if diags.HasError() {
		return
	}
	if !found {
		diags.AddError(missing, detail)
		return
	}
	diags.Append(set(ctx, &out)...)
}

func webhookSubscriptionStateFrom(ctx context.Context, row k0rdent.WebhookSubscription, prior webhookSubscriptionModel) (webhookSubscriptionModel, diag.Diagnostics) {
	return observedWebhookSubscriptionState(ctx, webhook.FromWire(row), prior)
}

func observedWebhookSubscriptionState(ctx context.Context, row webhook.Subscription, prior webhookSubscriptionModel) (webhookSubscriptionModel, diag.Diagnostics) {
	fields, diags := webhookSubscriptionFieldsFrom(ctx, row)
	out := webhookSubscriptionModel{
		ID:                        types.StringValue(row.ID()),
		SecretWO:                  types.StringNull(),
		SecretWOVersion:           prior.SecretWOVersion,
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

// The event catalog's limit, which the public contract doesn't carry.
const eventTypeMaxLength = 255

// The event catalog's pattern. The filter's contract declares none, so a miss only warns.
var eventTypePattern = regexp.MustCompile(`^[a-z0-9]+(?:\.[a-z0-9_]+){2,}$`)

var webhookURL = stringCheck{
	described: "must be an absolute http or https URL with a host",
	check: func(raw string) (string, string) {
		u, err := url.Parse(raw)
		if u != nil && u.User != nil {
			return "A URL with credentials in it",
				"The URL carries a user name or password, and it's stored in state as written. Take them " +
					"out: a receiver knows a delivery is genuine from its signature, under `secret_wo`."
		}
		switch {
		case err != nil:
			return "Not a URL", "The URL doesn't parse. Use an absolute http or https URL with a host."
		case !u.IsAbs() || u.Host == "":
			return "Not an absolute URL",
				"The URL has to be absolute, scheme and host included, such as " +
					"https://hooks.example.com/k0rdent. The platform POSTs to it from outside this configuration."
		case u.Scheme != "http" && u.Scheme != schemeHTTPS:
			return "Not an http or https URL",
				fmt.Sprintf("The URL uses %q, and the platform only delivers over http or https.", u.Scheme)
		}
		return "", ""
	},
}

type everyEventIsUnset struct{ described }

func (everyEventIsUnset) ValidateSet(_ context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() || len(req.ConfigValue.Elements()) > 0 {
		return
	}
	resp.Diagnostics.AddAttributeError(req.Path, "An empty event filter",
		"An empty `event_types` subscribes to every event, and so does leaving it out. Leave it out: "+
			"the platform answers both as an empty list, and only the attribute left out reads back "+
			"the way it was written.")
}

type eventTypesInCatalogForm struct{ described }

func createdSubscriptionID(ctx context.Context, meta *Meta, recoveryID string, before webhook.Subscriptions, endpoint string) (string, bool) {
	if recoveryID != "" {
		return recoveryID, true
	}
	if before == nil {
		return "", false
	}
	after, diags := listWebhookSubscriptions(ctx, meta)
	if diags.HasError() {
		return "", false
	}
	return after.UniqueAdditionAtURL(before, endpoint)
}
