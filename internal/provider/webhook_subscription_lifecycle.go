package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
