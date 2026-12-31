package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

// webhookTwins are the active subscriptions that get the same events.
func webhookTwins(rows webhook.Subscriptions, url string, events []string) webhook.Subscriptions {
	return slices.DeleteFunc(rows.Matching(url, events), func(row webhook.Subscription) bool {
		return row.IsActive != nil && !*row.IsActive
	})
}

func webhookAdoptLines(rows webhook.Subscriptions) (lines []string) {
	for _, row := range rows {
		if row.Id != nil {
			lines = append(lines, adoptLine(row.Id.String()))
		}
	}
	slices.Sort(lines)
	return lines
}

// planWebhookCreate checks for adoption or duplication during planning. It
// returns the subscription ID for adoption or "" and the reason for refusing
// `adopt_uid` or "". replaced is the ID of the row being replaced, if known.
// The provider reports list read failures during apply.
//
// It returns the ID of the subscription that apply takes over, or "", and why
// apply refuses the one in `adopt_uid`, or "".
func (r *webhookSubscriptionResource) planWebhookCreate(ctx context.Context, plan webhookSubscriptionModel, replaced string, ds *diag.Diagnostics) (adopted, blocked string) {
	if r.meta == nil || r.meta.Client == nil || plan.AdoptUID.IsUnknown() {
		return "", ""
	}
	if plan.URL.IsUnknown() || plan.EventTypes.IsUnknown() {
		return "", r.webhookGone(ctx, plan.AdoptUID.ValueString(), replaced, ds)
	}
	want, ok := webhookTakeoverWant(ctx, plan)
	if !ok {
		return "", ""
	}
	rows, d := readWebhookSubscriptions(ctx, r.meta)
	if d.HasError() {
		return "", ""
	}
	live, why := webhookToAdopt(rows, want)
	switch {
	case want.id == "":
	case why == "":
		ds.AddAttributeWarning(path.Root("url"), "The webhook subscription is the one in `adopt_uid`",
			"If this plan lists a create for it, apply sends no create. It rotates the subscription to `secret_wo` and then records it. "+
				movedAdvice(webhookSubscriptionKind, r.meta.createdFrom(replaced).needsStateRM(want.id)))
		warnParkedWebhookSecret(timeOrNull(live.PreviousSecretExpiresAt), ds)
		return want.id, ""
	case want.id != replaced && !r.ownRow(want.id):
		blocked = why
		warnWebhookNotAdopted(why, ds)
	}
	if twins := webhookTwins(rows, want.url, want.events); len(twins) > 0 {
		warnMatchingWebhook(twins, ds)
	}
	return "", blocked
}

func webhookTakeoverWant(ctx context.Context, plan webhookSubscriptionModel) (webhookWant, bool) {
	want := webhookWant{id: plan.AdoptUID.ValueString(), url: plan.URL.ValueString()}
	ok := plan.EventTypes.IsNull() || !plan.EventTypes.ElementsAs(ctx, &want.events, false).HasError()
	return want, ok
}

func warnWebhookCurrentSecret(id string, overlap types.Bool, ds *diag.Diagnostics) {
	if hasKnownValue(overlap) && !overlap.ValueBool() {
		ds.AddAttributeWarning(path.Root("rotation_overlap"), "Taking over drops the current signing secret",
			fmt.Sprintf("Taking over subscription %q drops its current signing secret at once. "+
				"Set `rotation_overlap = true` to keep it valid during the overlap.", id))
	}
}

func (r *webhookSubscriptionResource) warnWebhookDestination(ctx context.Context, plan webhookSubscriptionModel, oldID string, ds *diag.Diagnostics) {
	if r.meta == nil || r.meta.Client == nil || plan.AdoptUID.IsUnknown() ||
		plan.URL.IsUnknown() || plan.EventTypes.IsUnknown() {
		return
	}
	want, ok := webhookTakeoverWant(ctx, plan)
	if !ok {
		return
	}
	// Refresh already listed the subscriptions, including the destination.
	rows, read := webhookListOf(r.meta).list(ctx, r.meta)
	if read.HasError() {
		return
	}
	if want.id == "" || want.id == oldID {
		warnWebhookReplacementMatches(rows, oldID, want, ds)
	} else if live, why := webhookToAdopt(rows, want); why == "" {
		warnParkedWebhookSecret(timeOrNull(live.PreviousSecretExpiresAt), ds)
		warnWebhookCurrentSecret(want.id, plan.RotationOverlap, ds)
	}
}

func warnWebhookReplacementMatches(rows webhook.Subscriptions, oldID string, want webhookWant, ds *diag.Diagnostics) {
	others := slices.DeleteFunc(slices.Clone(rows), func(row webhook.Subscription) bool {
		return row.ID() == oldID || deref(row.Url) != want.url || row.IsActive != nil && !*row.IsActive
	})
	if len(others) == 0 {
		return
	}
	summary := "A webhook subscription already has this URL"
	if len(others.Matching(want.url, want.events)) > 0 {
		summary += " and event types"
	}
	var ids []string
	for _, row := range others {
		ids = append(ids, row.ID())
	}
	slices.Sort(ids)
	detail := fmt.Sprintf("The destination is already used by %s. ", quoteEach(ids))
	if slices.ContainsFunc(others, func(row webhook.Subscription) bool {
		filter := row.EventTypeFilter()
		return filter == nil || len(want.events) == 0 || slices.ContainsFunc(want.events, func(event string) bool {
			return slices.Contains(*filter, event)
		})
	}) {
		detail += "If the other subscription stays, this URL can receive each matching event twice. "
	}
	ds.AddAttributeWarning(path.Root("url"), summary, detail+
		"To avoid another subscription at this URL, choose a different URL, then plan again.")
}

// webhookGone returns why no configuration can adopt the subscription, for a
// plan that doesn't know the URL or event types yet. It returns "" if the plan
// can't tell.
func (r *webhookSubscriptionResource) webhookGone(ctx context.Context, id, replaced string, ds *diag.Diagnostics) string {
	if id == "" || id == replaced || r.ownRow(id) {
		return ""
	}
	rows, d := readWebhookSubscriptions(ctx, r.meta)
	if d.HasError() {
		return ""
	}
	why := webhookUnavailable(rows, id)
	if why != "" {
		warnWebhookNotAdopted(why, ds)
	}
	return why
}

func warnWebhookNotAdopted(why string, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root(adoptUIDAttribute), webhookNotAdopted, "Apply refuses this create and deletes nothing for it. "+why)
}

// parkedSecretDropped reports whether another rotation would invalidate a
// previous secret that hasn't expired. Both overlap settings
// discard that secret.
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

// warnParkedWebhookSecret warns that takeover can invalidate a secret
// receivers still use. The API doesn't identify the active secret or accept an
// idempotency key for rotation. Retrying can rotate the secret again.
func warnParkedWebhookSecret(until types.String, ds *diag.Diagnostics) {
	last, parked := parkedSecretDropped(until, types.BoolNull(), time.Now())
	if !parked {
		return
	}
	ds.AddAttributeWarning(path.Root(nameSecretWO), "This takeover drops the secret the last rotation parked",
		fmt.Sprintf("The last rotation parked the secret from before it, and that one works until %s. An earlier takeover that was stopped may have made that rotation. "+
			"The takeover has to rotate again, because the platform doesn't show which secret is in effect, and it keeps only one previous secret. "+
			"Give the receivers `secret_wo` first, or apply after that time. Receivers that still use the parked secret start refusing deliveries at once.", last))
}

// takeOver records the subscription that `adopt_uid` names. It can't compare
// the secret, so it rotates to the configured one first. If the takeover stops
// before saving the row, the next attempt rotates again if the subscription is still active.
func (r *webhookSubscriptionResource) takeOver(ctx context.Context, plan webhookSubscriptionModel, live webhook.Subscription, secret types.String, resp *resource.CreateResponse) {
	ds := &resp.Diagnostics
	plan.ID = types.StringValue(live.ID())
	if !r.adoptsAlone(live.ID(), ds) {
		return
	}
	if !r.meta.takeovers.take(ctx, plan.ID.ValueString(), resp.Private, ds) {
		addDeletedElsewhere(webhookSubscriptionKind, plan.ID.ValueString(), ds)
		return
	}
	rotated, ok := r.rotateSecret(r.webhookPermit(ctx, plan), plan, secret, ds)
	if !ok {
		stopWebhookTakeover(live.ID(), types.StringNull(), ds)
		return
	}
	out, found := r.read(ctx, rotated, ds)
	if !ds.HasError() && found && out.IsActive.Equal(types.BoolValue(false)) {
		ds.AddAttributeError(path.Root(adoptUIDAttribute), "The subscription was turned off during takeover",
			fmt.Sprintf("The platform turned off subscription %s during takeover. The rotation was accepted, and Terraform saved no state for this subscription. "+
				"Fix the server that receives the events, remove `adopt_uid`, and run `terraform apply` to create a new subscription.\n\n"+
				"To remove the disabled subscription, add a temporary webhook resource at an unused address with the original `url` and `event_types`. "+
				"Leave out `adopt_uid`, `secret_wo`, and `secret_wo_version`. Run these commands with that address, then remove the temporary block:\n\n"+
				"%s", live.ID(), shellCommands("    terraform import '<address>' "+live.ID()+"\n"+
				"    terraform destroy -target='<address>'")))
		return
	}
	if ds.HasError() || !found || !keptWebhookSecret(live, rotated, out, ds) {
		stopWebhookTakeover(live.ID(), rotated.PreviousSecretExpiresAt, ds)
		return
	}
	ds.Append(resp.State.Set(ctx, &out)...)
	clearPendingWebhook(ctx, resp.Private, ds)
}

// stopWebhookTakeover ends a takeover that may have rotated the secret already.
// until is when the secret from before that rotation stops working, if known.
func stopWebhookTakeover(id string, until types.String, ds *diag.Diagnostics) {
	window := "."
	if last, parked := parkedSecretDropped(until, types.BoolNull(), time.Now()); parked {
		window = ", which otherwise works until " + last + "."
	}
	ds.AddError(takeoverStoppedSummary(webhookSubscriptionKind), fmt.Sprintf("This apply ended before it had confirmed subscription %s, which `adopt_uid` names. "+
		"No state was recorded for this subscription. The platform may have rotated the secret to `secret_wo` already.\n\n"+
		"Give the receivers `secret_wo` before the next apply. That apply takes the subscription over and rotates again, "+
		"which ends the secret from before this apply at once%s", id, window))
}

// keptWebhookSecret checks for another rotation between the takeover's
// rotation and its final read. A second rotation can supersede `secret_wo`
// without a later refresh detecting the change.
func keptWebhookSecret(before webhook.Subscription, rotated, read webhookSubscriptionModel, ds *diag.Diagnostics) bool {
	ours := rotated.SecretVersion
	if ours.IsNull() && before.SecretVersion != nil {
		ours = types.Int64Value(*before.SecretVersion + 1) // The rotation's answer couldn't be read.
	}
	if ours.IsNull() || read.SecretVersion.IsNull() {
		ds.AddAttributeError(path.Root(nameSecretWO), "Could not confirm the webhook subscription's secret",
			"The takeover rotated the secret, but the platform didn't report a `secret_version` to compare. "+
				"So nothing shows whether `secret_wo` is the secret in effect.")
		return false
	}
	if read.SecretVersion.Equal(ours) {
		return true
	}
	ds.AddAttributeError(path.Root(nameSecretWO), "The webhook subscription's secret was rotated during the takeover",
		fmt.Sprintf("The takeover's own rotation made `secret_version` %s, and the subscription is at %s now. So something else rotated it, "+
			"and `secret_wo` isn't the secret in effect.", ours, read.SecretVersion))
	return false
}

// rotateSecret gives the subscription the configured secret, and returns the
// row with what the platform answered.
func (r *webhookSubscriptionResource) rotateSecret(ctx context.Context, state webhookSubscriptionModel, secret types.String, ds *diag.Diagnostics) (webhookSubscriptionModel, bool) {
	id := state.ID.ValueString()
	subscription, err := uuid.Parse(id)
	if err != nil {
		ds.AddError("The subscription's id isn't a UUID",
			fmt.Sprintf("State holds %q, and the platform names a subscription by UUID.", id))
		return state, false
	}
	overlap := state.RotationOverlap.ValueBool()
	body := k0rdent.RotateWebhookSubscriptionSecretJSONRequestBody{Secret: optionalString(secret), Overlap: &overlap}
	rotated, err := managedWrite(ctx, func(ctx context.Context) (webhook.RotationReceipt, error) {
		return r.meta.webhookScope().Client.RotateWebhookSubscriptionSecret(ctx, subscription, &body)
	})
	webhookListOf(r.meta).forget()
	answer := rotated.Answer
	switch {
	case rotated.IdentityMismatch:
		detail := "The platform returned a reply for a different subscription. Check the intended subscription before applying again." +
			errorRequestIDs(err)
		addDiagnosticHiding(ds, secret.ValueString(), "Could not rotate the webhook subscription's secret", detail, diag.SeverityError)
		return state, false
	case err != nil && (answer.HTTP == nil || answer.HTTP.StatusCode/100 != 2):
		addWebhookWriteError(ds, secret.ValueString(), "rotate the webhook subscription's secret", answer, err)
		return state, false
	case err != nil:
		// Leave secret_version null if the response can't be decoded.
		// Otherwise a later refresh could attribute an external
		// rotation to this apply.
		state.SecretVersion, state.RotatedAt, state.PreviousSecretExpiresAt =
			types.Int64Null(), types.StringNull(), types.StringNull()
		ds.AddWarning("The rotation's answer couldn't be read",
			fmt.Sprintf("The platform accepted the rotation with %d, and its body didn't decode, so the "+
				"new secret_version is read back from the subscription list instead.", answer.HTTP.StatusCode))
		return state, true
	}
	state.SecretVersion = types.Int64Value(rotated.Value.SecretVersion)
	state.RotatedAt = timeOrNull(&rotated.Value.RotatedAt)
	state.PreviousSecretExpiresAt = timeOrNull(rotated.Value.PreviousSecretExpiresAt)
	return state, true
}

// The platform uses the subscription UUID itself as the immutable identity.
// This endpoint only lists subscriptions. Never use the shared memo here.
func (r *webhookSubscriptionResource) webhookPermit(ctx context.Context, state webhookSubscriptionModel) context.Context {
	return withPermit(ctx, func(ctx context.Context) error {
		rows, failed := askWebhookSubscriptions(ctx, r.meta)
		if failed.diags.HasError() {
			return failed
		}
		if _, ok := rows.Identified().ByID(state.ID.ValueString()); !ok {
			return errDeleteTargetGone
		}
		return nil
	})
}

// webhookDeletePermit uses webhookPermit unless the platform accepted the
// create and no list has returned the subscription yet. In that case, absence
// from the list doesn't confirm deletion. Send the delete by UUID. Use the row
// for this check because Core omits private data during the delete phase of a
// tainted row's replacement.
func (r *webhookSubscriptionResource) webhookDeletePermit(ctx context.Context, state webhookSubscriptionModel) context.Context {
	if state.IsActive.IsNull() && hasInitialWebhookSecret(state.webhookSubscriptionFields) {
		return withPermit(ctx, func(context.Context) error { return nil })
	}
	return r.webhookPermit(ctx, state)
}

// awaitsListing reports whether the platform accepted the create of id, and may
// still leave it out of the list.
func (r *webhookSubscriptionResource) awaitsListing(ctx context.Context, private privateState, id string) bool {
	pending, marked := webhookPendingCreateKey.get(ctx, private)
	until, timed := webhookPendingUntilKey.get(ctx, private)
	return marked && pending == id && (!timed || webhookListOf(r.meta).clock().Before(until))
}

func clearPendingWebhook(ctx context.Context, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(webhookPendingCreateKey.clear(ctx, private)...)
	diags.Append(webhookPendingUntilKey.clear(ctx, private)...)
}

// warnMatchingWebhook tells of the subscriptions that get the same events. The
// platform allows them, and only the configuration can say whose they are.
func warnMatchingWebhook(rows webhook.Subscriptions, ds *diag.Diagnostics) {
	matches := "The subscription list omitted the matching UUID. Ask the platform operator for it."
	if lines := webhookAdoptLines(rows); len(lines) > 0 {
		matches = "If the matching subscription belongs to this configuration and no state holds it, for example after a lost state, " +
			"take it over instead with this line in the resource. Apply then rotates it to `secret_wo`.\n\n" + strings.Join(lines, "\n")
	}
	ds.AddAttributeWarning(path.Root("url"), "A webhook subscription already has this URL and event types",
		"If this plan lists a create, apply makes another subscription, and `url` gets each event from both. "+
			"A `create_before_destroy` replacement deletes the old one right after.\n\n"+matches)
}
