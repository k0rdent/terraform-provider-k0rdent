package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Both plan and apply look up the requested name before creation. The plan
// warns about the expected outcome. Rejecting the plan would block `terraform
// destroy`, which first plans a create for a tainted row.

// recoverExisting looks for an object under the create's name. It reports false
// if the name is free, and the create can be sent.
func (s *createSubmission) recoverExisting(ctx context.Context) (createEnd, bool) {
	c := s.c
	id := c.key.id
	if c.key.madeUp {
		// Nothing of an earlier run can be found under a new random ID.
		takesNothing(ctx)
		c.place.warnLeftovers(ctx, id, &s.diags)
		return createEnd{}, false
	}
	l := c.lookup(ctx, id)
	for l.found && !l.failed() && goingAway(l.state) && c.waitDeleting != nil {
		takesNothing(ctx)
		if err := c.waitDeleting(ctx, id); err != nil {
			c.addStillDeleting(&s.diags, id, err)
			return s.failed()
		}
		// The original object may be gone, active again, or replaced by
		// another object with the same name.
		l = c.lookup(ctx, id)
	}
	switch {
	case l.failed():
		c.addUnread(&s.diags, id, l)
		return s.failed()
	case !l.found:
		takesNothing(ctx)
		c.place.warnLeftovers(ctx, id, &s.diags)
		return createEnd{}, false
	case c.proof(id, l) == "":
		takesNothing(ctx)
		c.addNotOurs(&s.diags, id, l, "was stopped before sending it", createAnswer{})
		return s.failed()
	case refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid):
		return s.failed()
	}
	summary := fmt.Sprintf("The %s matches the original create token", c.kind)
	if !c.key.durableToken || c.key.token != "" && c.key.token != l.token {
		summary = fmt.Sprintf("The %s has the UID in `adopt_uid`", c.kind)
	}
	s.diags.AddWarning(summary, redactDiagnosticText(fmt.Sprintf(
		"Reading %s %q before create confirmed that %s. No create was sent. This apply continues with that object.",
		aKindMidSentence(c.kind), id, c.proof(id, l))))
	return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, claimed: true}}, true
}

// foundObject is what a plan found under the name of a create.
type foundObject struct {
	kind     string
	key      createKey
	live     createLookup
	importID string
	// takes says what a takeover does with this kind.
	takes string
}

// warn says what apply does with the object, if it creates one here.
func (f foundObject) warn(ds *diag.Diagnostics) {
	id, at := f.key.id, path.Root("id")
	if f.live.owner != "" {
		summary, detail := platformOwned(f.kind, f.live, id, f.importID)
		ds.AddAttributeWarning(at, summary, detail)
		return
	}
	proof, cannot := f.key.provenance(f.kind, id, f.live)
	switch {
	case proof == "":
		ds.AddAttributeWarning(at, fmt.Sprintf("The %s %q already exists", f.kind, id), redactDiagnosticText(fmt.Sprintf(
			"The platform reports it as `%s`, and %s.\n\n%s%s", f.live.state, cannot, importRecoveryTaintCaveat, notOursAdvice(f.kind, f.key, f.live))))
	case f.live.state == failedState:
		ds.AddAttributeWarning(at, fmt.Sprintf("The %s %q has failed", f.kind, id), redactDiagnosticText(fmt.Sprintf(
			"The platform reports it as `%s`, and %s. If this plan lists a create for it, apply sends it nothing and fails. "+
				"If the platform shows that its create is what failed, state then records it, and the next plan replaces it.", failedState, proof)))
	case f.key.derived && f.key.durableToken:
		warnDerivedCreateExists(ds, f.kind, id)
	case f.key.adopts(f.live.uid, f.live.token):
		ds.AddAttributeWarning(at, redactDiagnosticText(fmt.Sprintf("The %s %q has the UID in `adopt_uid`", f.kind, id)), f.takes+movedAdvice(f.kind))
	default:
		ds.AddAttributeWarning(at, redactDiagnosticText(fmt.Sprintf("The %s %q matches the configured create token", f.kind, id)), f.takes+movedAdvice(f.kind))
	}
}

// plannedKey is the key of a planned create, as far as the plan knows it. It
// reports false if nothing can be said yet about an object under its name.
func plannedKey(ctx context.Context, config tfsdk.Config, id string, derived, tagged bool, ds *diag.Diagnostics) (createKey, bool) {
	key := createKey{id: id, derived: derived, hasTags: tagged}
	token := types.StringNull()
	if tagged || derived {
		token = configuredCreateToken(ctx, config, ds)
	}
	adopt := configuredAdoptUID(ctx, config, ds)
	if ds.HasError() || token.IsUnknown() || adopt.IsUnknown() {
		return key, false
	}
	key.adoptUID = adopt.ValueString()
	key.durableToken = !token.IsNull()
	if tagged {
		key.token = token.ValueString()
	}
	return key, true
}

func isCreatePlan(req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	return req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull()
}

const importRecoveryTaintCaveat = "Terraform hides taint from this lookup, so the provider can't tell an object " +
	"this state holds tainted from a create from empty state. If this state holds it tainted, Terraform plans " +
	"to replace it. If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n"

// movedAdvice covers a rename without a `moved` block. Each provider alias runs
// as its own process, so the plan of the create can't see the delete.
func movedAdvice(kind string) string {
	return fmt.Sprintf(" If this plan also destroys the %s at another address, don't apply it. Add a `moved` block and plan again. "+
		"Otherwise the apply can delete the %s. Between two provider aliases, it can do so even after the takeover.", kind, kind)
}

func warnDerivedCreateExists(ds *diag.Diagnostics, kind, id string) {
	ds.AddAttributeWarning(path.Root("id"), "An object already exists at the derived ID",
		fmt.Sprintf("Applying with the same `create_token` will try to adopt %q, as it would after an interrupted create.", id)+" If you intend to replace it with refresh skipped, change `create_token` instead. "+
			"This includes a tainted resource, `-replace` and `create_before_destroy`."+movedAdvice(kind))
}
