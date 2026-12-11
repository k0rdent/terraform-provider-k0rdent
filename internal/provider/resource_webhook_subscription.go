package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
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

func (r *webhookSubscriptionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[webhookSubscriptionResourceSuffix].version(),
		MarkdownDescription: "The platform sends notification events to the server at `url` with HTTP POST. It signs each " +
			"event with HMAC-SHA256. Your server verifies the signature with the same secret.\n\nIt takes no " +
			"`region` and no `project`. A subscription belongs to the provider credential's organization on " +
			"the global tier. It receives events from every project in that organization. `event_types` " +
			"filters by event type. A receiver that serves one project should check each event's `project` " +
			"and drop events for other projects. The API has no project or cluster filter. An event with no " +
			"`project` may still concern yours: it concerns no single project, or was recorded before " +
			"events carried one. On API v1.3.0 and v1.3.1, any organization member can create, rotate and " +
			"delete subscriptions without an admin role. A service account with project roles can too.\n\n" +
			"**The signing secret never reaches state.** The platform shows the signing secret once. The " +
			"provider keeps it out of plans and state. Supply `secret_wo`, ideally from a secrets manager's " +
			"ephemeral resource. Bump `secret_wo_version` when the secret changes. Creating or replacing a " +
			"subscription requires `secret_wo` and Terraform 1.11 or later. Without it, the platform would " +
			"create a secret you can't read back. Receivers that verify signatures would refuse each " +
			"delivery. The platform dead-letters a refused delivery immediately. A subscription already " +
			"made can be imported and managed without it.\n\n**A new secret rotates the same subscription.** " +
			"Bumping `secret_wo_version` calls the platform's rotation, which keeps the id and every " +
			"delivery still queued for your `url`. By default, the previous secret remains valid for 24 " +
			"hours. Each delivery carries signatures for both secrets so receivers can switch during that " +
			"window.\n\n**A subscription the platform turned off is replaced.** When deliveries to your `url` " +
			"keep failing, the platform turns the subscription off for good, and `is_active` reads `false`. " +
			"The next plan replaces it, under a new id. Fix the server that receives the events first, or " +
			"the new subscription gets turned off too.\n\nThe `" +
			ResourceName(webhookSubscriptionDataSourceSuffix) +
			"` data source reports the last successful delivery and consecutive failures. These values " +
			"change as deliveries run.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The subscription's id, a UUID the platform assigns. It's what an import names.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"url": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Absolute `http` or `https` URL the platform POSTs events to. Plain " +
					"`http` is accepted for a receiver on an internal network. It must be reachable " +
					"from the platform's egress addresses, which your platform operator publishes. " +
					"There's no update for it, so a change replaces the subscription, under a new id.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{webhookURL},
			},
			"event_types": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "The event types to deliver, such as `io.k0rdent.workflow.cluster.create.v1`: " +
					"dotted lower case, at least three segments, as the event catalog names them. A name " +
					"outside that form is warned about at plan time, not refused. Leave it out to " +
					"receive every event. There's no update for it, so a change replaces the " +
					"subscription." +
					knownGap("The event catalog that lists them is provider personnel only, so a tenant "+
						"can't read the names and a configuration writes them as literals."),
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
				Validators:    []validator.Set{everyEventIsUnset{"must name at least one event type, or be left out to receive every event"}, eventTypesInCatalogForm{"warns about an event type outside the catalog's form"}},
			},
			"secret_wo": schema.StringAttribute{
				Optional:  true,
				WriteOnly: true,
				MarkdownDescription: "The signing secret, at least " +
					fmt.Sprint(k0rdent.CreateWebhookSubscriptionJSONBodySecretMinLength) + " characters. Write-only: Terraform " +
					"passes it to the provider and never stores it, so it's never in state or a plan. " +
					"Terraform can't see it change, so set `secret_wo_version` beside it and change " +
					"that whenever this changes. Required to create or replace a subscription. Needs " +
					"Terraform 1.11 or later.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(k0rdent.CreateWebhookSubscriptionJSONBodySecretMinLength)},
			},
			"secret_wo_version": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Any number that changes when `secret_wo` does. A change rotates the secret in place: the id, " +
					"the endpoint and everything queued for it stay. If the version becomes known at apply, " +
					"rotation runs only when it differs from state. This includes a version taken from another " +
					"resource's ID. Removing it, with `secret_wo`, sends nothing and leaves the platform's secret " +
					"as it is. After an import the provider can't know which secret the platform holds, so the " +
					"first apply that sets this rotates to `secret_wo`. A rotation made outside Terraform clears it " +
					"on the next refresh, so the plan after it rotates back.\n\nRotate once per overlap. The platform " +
					"keeps only the most recent previous secret. A second rotation before " +
					"`previous_secret_expires_at` drops the first old secret. Receivers still using it begin " +
					"refusing deliveries. The plan warns when that's about to happen.",
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"rotation_overlap": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
				MarkdownDescription: "Whether a rotation keeps the previous secret valid for the 24 hours that follow. Defaults to " +
					"`true`. Set `false` to cut over immediately after a leak. Receivers still using the old secret " +
					"refuse deliveries. The platform treats those refusals as permanent. It applies to the next " +
					"rotation and changing it on its own sends nothing.",
			},
			"secret_version": schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "The platform's count of signing secrets, 1 for the first and one " +
					"more for each rotation. Every delivery carries it as `X-K0r-Signature-Version`, so " +
					"receivers can tell whether they've caught up. It isn't `secret_wo_version`.",
				PlanModifiers: []planmodifier.Int64{keepUnlessChanged("secret_wo_version")},
			},
			nameIsActive: schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "Whether the platform delivers events to your `url`. `false` means deliveries to `url` kept " +
					"failing and the platform turned the subscription off. To resume delivery, delete and recreate " +
					"the subscription. So when a refresh reads `false`, the plan does that, the new one gets a new " +
					"id, and the plan warns why. That needs `secret_wo`: without it the plan only warns.",
				PlanModifiers: []planmodifier.Bool{keepUnlessChanged("secret_wo_version")},
			},
			nameCreatedAt: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "When the subscription was created, as RFC 3339.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameDisabledAt: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: webhookDisabledAtDescription,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"rotated_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "When the secret was last rotated, as RFC 3339. Null if it never has been.",
				PlanModifiers:       []planmodifier.String{keepUnlessChanged("secret_wo_version")},
			},
			// The overlap also closes on its own, so only a null is sure to read back the same.
			"previous_secret_expires_at": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "When the previous secret stops being accepted, as RFC 3339. Only " +
					"set while a rotation's overlap is open, so a refresh after it closes reads null.",
				PlanModifiers: []planmodifier.String{keepUnlessChanged("secret_wo_version").whileNull()},
			},
		},
	}
	describeReplacement(&resp.Schema, "subscription")
}

func (r *webhookSubscriptionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *webhookSubscriptionResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.RequiredTogether(path.MatchRoot("secret_wo"), path.MatchRoot("secret_wo_version")),
	}
}

func (r *webhookSubscriptionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	const action = "create the webhook subscription"
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan webhookSubscriptionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	// A write-only value is null in the plan. Only the configuration has it.
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("secret_wo"), &secret)...)
	k0rdent.RegisterDiagnosticSecret(secret.ValueString())
	body := k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: plan.URL.ValueString(), Secret: optionalString(secret)}
	if !plan.EventTypes.IsNull() {
		body.EventTypes = &[]string{}
		resp.Diagnostics.Append(plan.EventTypes.ElementsAs(ctx, body.EventTypes, false)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	// Listed first so an unreadable answer can still be matched. A failed list costs only that.
	before, _ := listWebhookSubscriptions(ctx, r.meta)

	created, err := r.meta.webhookScope().Client.CreateWebhookSubscription(ctx, body)
	webhookListOf(r.meta).forget()
	answer := created.Answer
	var id string
	switch {
	case err == nil:
		id = created.Value.Id.String()
		plan.CreatedAt = timeOrNull(&created.Value.CreatedAt)
	case answer.HTTP != nil && answer.HTTP.StatusCode/100 == 2:
		// An accepted response can carry a decode error and still give a recovery ID.
		var found bool
		if id, found = createdSubscriptionID(ctx, r.meta, created.RecoveryID, before, plan.URL.ValueString()); !found {
			addWebhookWriteError(&resp.Diagnostics, secret.ValueString(), action, answer, err)
			addLostCreateAdvice(&resp.Diagnostics)
			return
		}
		plan.CreatedAt = types.StringNull()
	default:
		addWebhookWriteError(&resp.Diagnostics, secret.ValueString(), action, answer, err)
		if answer.HTTP == nil || answer.HTTP.StatusCode >= http.StatusInternalServerError {
			addLostCreateAdvice(&resp.Diagnostics)
		}
		return
	}
	// Recorded before the read, so a failed read doesn't lead to a second create.
	plan = webhookSubscriptionModel{
		ID:                        types.StringValue(id),
		SecretWOVersion:           plan.SecretWOVersion,
		RotationOverlap:           plan.RotationOverlap,
		webhookSubscriptionFields: webhookSubscriptionFields{URL: plan.URL, EventTypes: plan.EventTypes, CreatedAt: plan.CreatedAt},
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(webhookPendingCreateKey.set(ctx, resp.Private, id)...)
	resp.Diagnostics.Append(webhookPendingUntilKey.set(ctx, resp.Private, r.webhookDeadline())...)
	if r.settleAcceptedCreate(ctx, plan, resp.State.Set, &resp.Diagnostics, id) {
		clearPendingWebhook(ctx, resp.Private, &resp.Diagnostics)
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

func (eventTypesInCatalogForm) ValidateSet(ctx context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	var names []types.String
	resp.Diagnostics.Append(req.ConfigValue.ElementsAs(ctx, &names, false)...)
	var odd []string
	for _, n := range names {
		if n.IsUnknown() || n.IsNull() {
			continue
		}
		if v := n.ValueString(); len(v) > eventTypeMaxLength || !eventTypePattern.MatchString(v) {
			odd = append(odd, fmt.Sprintf("%q", v))
		}
	}
	if len(odd) == 0 {
		return
	}
	resp.Diagnostics.AddAttributeWarning(req.Path, "An event type the catalog wouldn't name",
		fmt.Sprintf("%s isn't in the form the event catalog names event types in: dotted lower case, at "+
			"least three segments and at most %d characters, such as io.k0rdent.workflow.cluster.create.v1. The "+
			"platform may accept it, and no delivered event is named that way, so it would match nothing.",
			strings.Join(odd, ", "), eventTypeMaxLength))
}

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
