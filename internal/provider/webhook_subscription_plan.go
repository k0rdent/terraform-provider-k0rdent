package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	webhookUnsignedSummary = "A new subscription needs a signing secret"
	webhookUnsignedAdvice  = "Set `secret_wo` and `secret_wo_version`. Without them the platform generates a secret and " +
		"answers it once, and this provider keeps no secret in state, so nobody could read it: a " +
		"receiver that verifies signatures would refuse every delivery, and the platform " +
		"dead-letters a refused delivery at once. `secret_wo` is write-only, which needs " +
		"Terraform 1.11 or later. A subscription made some other way can be imported without one."
)

// webhookWithoutSecretKey marks the plan of a create that lacks its secret.
// Terraform hands a replacement's planned private data to its delete, so the
// delete can stop before it removes a subscription the create can't remake.
var webhookWithoutSecretKey = privateKey[bool]{"create_without_secret", "the missing signing secret"}

// webhookNotAdoptedKey does the same for a create that can't take over the
// subscription in `adopt_uid`, and says why.
var webhookNotAdoptedKey = privateKey[string]{"adoption_refused", "why the takeover is refused"}

// webhookAdoptUIDSpentKey holds the subscription that `adopt_uid` named when a
// replacement at this address deleted it. A UUID never comes back, so an
// `adopt_uid` that still names it asks for nothing.
var webhookAdoptUIDSpentKey = privateKey[string]{"adopt_uid_spent", "that `adopt_uid` names a deleted subscription"}

func clearWebhookMarks(ctx context.Context, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(webhookWithoutSecretKey.clear(ctx, resp.Private)...)
	resp.Diagnostics.Append(webhookNotAdoptedKey.clear(ctx, resp.Private)...)
}

func planNewWebhook(ctx context.Context, adoptUID, secret types.String, resp *resource.ModifyPlanResponse) {
	// A subscription adopted with `adopt_uid` may already have a rotation
	// history. Adoption rotates its secret again.
	if adoptUID.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("secret_version"), initialWebhookSecretVersion)...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("rotated_at"), types.StringNull())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(previousSecretExpiresAtAttribute), types.StringNull())...)
	}
	if secret.IsNull() {
		// The plan `terraform destroy` makes first plans a tainted
		// subscription as a create, so an error here would stop it.
		resp.Diagnostics.Append(webhookWithoutSecretKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.AddAttributeWarning(path.Root(nameSecretWO), webhookUnsignedSummary,
			"Applying this plan stops before it creates or deletes the subscription. "+webhookUnsignedAdvice)
	}
}

func (r *webhookSubscriptionResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer settleRow(ctx, r.meta, req, resp)
	if req.Plan.Raw.IsNull() {
		clearWebhookMarks(ctx, resp)
		r.planWebhookRow(ctx, req, resp)
		r.planMovingRemoval(ctx, req, resp)
		return
	}
	resp.Diagnostics.Append(movingRemovedKey.clear(ctx, resp.Private)...)
	var plan, state webhookSubscriptionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var secret types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(nameSecretWO), &secret)...)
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
	if !inState {
		r.planWebhookWithoutRow(ctx, req, resp, plan, secret)
		return
	}
	clearWebhookMarks(ctx, resp)
	r.planMoveIsOver(ctx, req, resp)
	r.planWebhookRow(ctx, req, resp)
	r.planWebhookChange(ctx, plan, state, secret, resp)
}

// planMovingRemoval marks the delete of a row that an earlier apply kept, because
// its subscription was moving to another address. The delete then stops, unless
// it's part of a destroy.
func (r *webhookSubscriptionResource) planMovingRemoval(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	resp.Diagnostics.Append(movingRemovedKey.clear(ctx, resp.Private)...)
	uid := rowUID(ctx, req, &resp.Diagnostics)
	moving, _ := movingKey.get(ctx, req.Private)
	if !moving || r.meta == nil {
		return
	}
	if !r.meta.plannedIDs.refreshedRow(uid) {
		if leave, _ := leaveObjectKey.get(ctx, resp.Private); leave == 0 && !r.meta.readByThisCommand(ctx, req.Private) {
			resp.Diagnostics.AddWarning("This plan deletes a webhook subscription whose move stopped",
				fmt.Sprintf("An earlier apply kept this row of subscription %s, because the subscription hadn't safely reached its new address. "+
					"With `-refresh=false`, the provider can't tell an apply from a destroy, so the delete doesn't stop.\n\n"+keepObjectAdvice, uid))
		}
		return
	}
	if deposed, _ := movingDeposedKey.get(ctx, req.Private); deposed {
		resp.Diagnostics.AddWarning("This plan deletes the old copy of a webhook subscription",
			fmt.Sprintf("An earlier apply kept the old copy of subscription %s, because the subscription hadn't safely reached its new address. "+
				"The next apply deletes the subscription, unless the new address has it by then.\n\n"+webhookDeposedAdvice, uid))
		return
	}
	resp.Diagnostics.Append(movingRemovedKey.set(ctx, resp.Private, true)...)
	if leave, _ := leaveObjectKey.get(ctx, resp.Private); leave > 0 {
		return
	}
	resp.Diagnostics.AddWarning("An apply stops at the old row of this webhook subscription",
		fmt.Sprintf("An earlier apply kept this row of subscription %s, because the subscription hadn't safely reached its new address. "+
			"If `terraform apply` removes the row now, it stops there and sends no delete, unless the new address has the subscription by then. "+
			"`terraform destroy` isn't held up.\n\n"+keepObjectAdvice+"\n\n"+deleteMovingAdvice, uid))
}

// planMoveIsOver plans a row that stays at its address, or got a new one with a
// `moved` block. If an earlier apply kept it because its subscription was moving,
// that move is over. Terraform saves a cleared mark only with a change, so the
// plan has one: an update that sends no write.
func (r *webhookSubscriptionResource) planMoveIsOver(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if moving, _ := movingKey.get(ctx, req.Private); !moving {
		return
	}
	resp.Diagnostics.Append(movingKey.clear(ctx, resp.Private)...)
	resp.Diagnostics.Append(movingDeposedKey.clear(ctx, resp.Private)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(previousSecretExpiresAtAttribute), types.StringUnknown())...)
}

// webhookDeposedAdvice is for the old copy of a create_before_destroy replacement.
// `terraform state rm` takes the new copy at that address out as well.
var webhookDeposedAdvice = "The old copy is a deposed object, and its address also holds the subscription that replaced it. " +
	"To keep both, note the current `id` that the first command shows, before you run the others:\n\n" +
	shellCommands("    terraform state show '<old address>'\n"+
		"    terraform state rm '<old address>'\n"+
		"    terraform import '<old address>' <current id>\n"+
		"    terraform apply")

// refreshedRow reports whether this walk refreshed a row of the object.
func (p *plannedIDs) refreshedRow(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := p.rows[uid]
	return rows != nil && rows.read > 0
}

// planWebhookWithoutRow plans a subscription that state doesn't hold: a new one
// or an adoption.
func (r *webhookSubscriptionResource) planWebhookWithoutRow(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse,
	plan webhookSubscriptionModel, secret types.String) {
	planNewWebhook(ctx, plan.AdoptUID, secret, resp)
	if spent, _ := webhookAdoptUIDSpentKey.get(ctx, req.Private); spent != "" && spent == plan.AdoptUID.ValueString() {
		plan.AdoptUID = types.StringNull()
	}
	adopted, blocked := r.planWebhookCreate(ctx, plan, heldUID(ctx, req.Private), &resp.Diagnostics)
	if adopted != "" && hasKnownValue(secret) {
		warnWebhookCurrentSecret(adopted, plan.RotationOverlap, &resp.Diagnostics)
	}
	if blocked != "" {
		resp.Diagnostics.Append(webhookNotAdoptedKey.set(ctx, resp.Private, blocked)...)
	}
	r.planNewWebhookAddress(ctx, req.Private, adopted, &resp.Diagnostics)
}

// planWebhookChange plans what a changed destination, a subscription the
// platform turned off, or a new secret version does to the subscription in state.
func (r *webhookSubscriptionResource) planWebhookChange(ctx context.Context, plan, state webhookSubscriptionModel, secret types.String, resp *resource.ModifyPlanResponse) {
	if !plan.URL.Equal(state.URL) || !plan.EventTypes.Equal(state.EventTypes) {
		if secret.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root(nameSecretWO), webhookUnsignedSummary, webhookUnsignedAdvice+"\n\n"+refusedDestroyAdvice)
		} else if hasKnownValue(secret) {
			r.warnWebhookDestination(ctx, plan, state.ID.ValueString(), &resp.Diagnostics)
		}
		return
	}
	if state.IsActive.Equal(types.BoolValue(false)) {
		r.replaceDisabled(ctx, state, secret, resp)
		if hasKnownValue(secret) {
			r.warnWebhookDestination(ctx, plan, state.ID.ValueString(), &resp.Diagnostics)
		}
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

func rotates(prior, planned types.Int64) bool {
	return !planned.IsNull() && !planned.IsUnknown() && !planned.Equal(prior)
}
