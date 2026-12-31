package provider

import (
	"context"
	"fmt"
	"time"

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
	lookedAt := time.Now()
	l := c.lookup(ctx, id)
	for l.found && !l.failed() && goingAway(l.state) && c.waitDeleting != nil {
		takesNothing(ctx)
		if err := c.waitDeleting(ctx, id); err != nil {
			c.addStillDeleting(&s.diags, id, err)
			return s.failed()
		}
		// The original object may be gone, active again, or replaced by
		// another object with the same name.
		lookedAt = time.Now()
		l = c.lookup(ctx, id)
	}
	switch {
	case l.failed():
		c.addUnread(&s.diags, id, l)
		return s.failed()
	case !l.found:
		missesUID(ctx)
		c.place.warnLeftovers(ctx, id, &s.diags)
		return createEnd{}, false
	case c.proof(id, l) == "":
		missesUID(ctx)
		c.addNotOurs(&s.diags, id, l, "", createAnswer{})
		return s.failed()
	case refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid):
		return s.failed()
	case s.refusesAliasToken(ctx, l):
		return s.failed()
	}
	summary := fmt.Sprintf("The %s exists from an earlier apply", c.kind)
	if !c.key.durableToken || c.key.token != "" && c.key.token != l.token {
		summary = fmt.Sprintf("The %s has the UID in `adopt_uid`", c.kind)
	}
	s.diags.AddWarning(summary, redactDiagnosticText(fmt.Sprintf(
		"This apply takes over %q, because %s.", id, c.proof(id, l))))
	return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, claimed: true, lookedAt: lookedAt}}, true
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
	elsewhere := movedAdvice(f.kind, f.key.from.needsStateRM(f.live.uid))
	switch {
	case proof == "":
		ds.AddAttributeWarning(at, fmt.Sprintf("The %s %q already exists", f.kind, id), redactDiagnosticText(fmt.Sprintf(
			"It's `%s`, and nothing shows that this configuration created it: %s.\n\n%s\n\n%s", f.live.state, cannot, notOursAdvice(f.kind, f.key, f.live), taintCaveat)))
	case f.live.state == failedState:
		ds.AddAttributeWarning(at, fmt.Sprintf("The %s %q has failed", f.kind, id), redactDiagnosticText(fmt.Sprintf(
			"The platform reports it as `%s`, and %s. If this plan lists a create for it, apply sends it nothing and fails. "+
				"If the platform shows that its create is what failed, state then records it, and the next plan replaces it.", failedState, proof)))
	case f.key.derived && f.key.durableToken:
		warnDerivedCreateExists(ds, id, elsewhere)
	case f.key.adopts(f.live.uid, f.live.token):
		ds.AddAttributeWarning(at, redactDiagnosticText(fmt.Sprintf("The %s %q has the UID in `adopt_uid`", f.kind, id)), f.takes+"\n\n"+elsewhere)
	default:
		ds.AddAttributeWarning(at, redactDiagnosticText(fmt.Sprintf("The %s %q exists from an earlier apply", f.kind, id)), "This apply takes it over, because its create token matches. "+nothingToDo+"\n\n"+f.takes+"\n\n"+elsewhere)
	}
}

// warnUndecided says what apply does with the object if the plan doesn't know the
// `create_token` or `adopt_uid` yet. The plan is the only place for this advice:
// a create that Terraform or the provider refuses during the apply doesn't stop
// the delete at another address.
func (f foundObject) warnUndecided(ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), redactDiagnosticText(fmt.Sprintf("The %s %q already exists", f.kind, f.key.id)), redactDiagnosticText(fmt.Sprintf(
		"This plan doesn't know the resource's `create_token` or `adopt_uid` yet. If this plan lists a create for it, the apply takes the %s over only if one of them proves that it's its own.\n\n", f.kind)+
		movedAdvice(f.kind, f.key.from.needsStateRM(f.live.uid))))
}

// plannedKey is the key of a planned create, as far as the plan knows it. It
// reports false if nothing can be said yet about an object under its name.
func plannedKey(ctx context.Context, config tfsdk.Config, id string, derived, tagged bool, ds *diag.Diagnostics) (createKey, bool) {
	key := createKey{id: id, derived: derived, hasTags: tagged}
	if from, ok := ctx.Value(createdFromKey{}).(createdFrom); ok {
		key.from = from
	}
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

// taintCaveat is in every such warning, because Terraform hides taint from the
// provider: a tainted object looks like one that this state doesn't hold.
var taintCaveat = "If this plan replaces it because it's tainted, the apply can delete it. To keep it, run " + shellCommands("terraform untaint '<address>'", " and plan again.")

// unattendedTaintCaveat is for a create that recovers without a manual command,
// for example in a pipeline.
const unattendedTaintCaveat = "If this plan replaces it because it's tainted, the apply can delete it. To keep it, untaint it and plan again."

// nothingToDo follows the sentence that says why a create takes an object over.
const nothingToDo = "You don't need to do anything, unless another address or configuration has it."

func warnDerivedCreateExists(ds *diag.Diagnostics, id, elsewhere string) {
	ds.AddAttributeWarning(path.Root("id"), "An object already exists at the derived ID",
		fmt.Sprintf("This apply takes over %q, because its ID comes from this `create_token`. %s To replace the object with refresh skipped, change `create_token` instead.\n\n", id, nothingToDo)+elsewhere)
}
