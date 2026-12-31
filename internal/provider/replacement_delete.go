package provider

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// stops reports the delete half of a replacement whose create would be
// refused. It then sends nothing, and the row stays.
func (v nameView) stops(ctx context.Context, req resource.DeleteRequest, ds *diag.Diagnostics) bool {
	mark, replacing := replacementKey.get(ctx, req.Private)
	if !replacing {
		return false
	}
	own, _ := v.idIn(ctx, v.meta, req.State.GetAttribute)
	if !mark.Invalid.none() {
		v.refuse(own, mark.Invalid, ds)
		return true
	}
	next := mark.at(v.resourceType)
	if v.refusesPlatformReplacement(ctx, req.State, own, next, mark.Unnamed, ds) {
		return true
	}
	if mark.Undecided {
		return false
	}
	held := rowUIDOf(ctx, req)
	changed, err := v.recovered(ctx, mark, held)
	if err == nil && !changed.none() {
		ds.AddError(changed.Summary, changed.Detail)
		return true
	}
	var why createRefusal
	if err == nil {
		why, err = v.inTheWay(ctx, mark, own, held, req.Private)
		if mark.Unknown && !unserved(err) {
			// The name can't be checked, so a refused read of the rest doesn't
			// stop a replacement that may well work.
			err = nil
		}
	}
	switch {
	case err != nil:
		advice := fmt.Sprintf("Nothing was sent, and the row stays in state. Before a replacement deletes %q, it checks what the new %s needs.", own.id, v.kind)
		if unserved(err) {
			advice += fmt.Sprintf("\n\nOnce the platform answers, apply again. If it never does, put the changed arguments back to keep %q, "+
				"or run "+shellCommands("terraform untaint '<address>'", " if it's tainted.")+"\n\n"+
				"See the section \"Replacement when the new ID is in use\" of the guide \"Known limitations\".", own.id)
		}
		addAdvisedError(ds, fmt.Sprintf("Could not check whether the %s can be replaced", v.kind), advice, err)
	case !why.none():
		v.refuse(own, why, ds)
	}
	return err != nil || !why.none()
}

func (v nameView) refusesPlatformReplacement(ctx context.Context, state tfsdk.State, own, next plannedID, unnamed bool, ds *diag.Diagnostics) bool {
	owner, platforms := "", false
	if v.ownedBy != "" {
		owner, platforms = platformOwner(ctx, v.ownedBy, v.ownedValue, state)
	}
	if platforms && (next == own || unnamed) {
		// The tenant can neither delete it nor create it again, and the
		// configuration doesn't ask for an object of another name.
		summary, detail := platformOwned(v.kind, createLookup{owner: owner, ownedBy: v.ownedBy}, own.id, v.importID(own))
		v.refuse(own, createRefusal{summary, detail}, ds)
		return true
	}
	return false
}

// inTheWay is why the create half would be refused, as the platform is now.
func (v nameView) inTheWay(ctx context.Context, mark replacementMark, own plannedID, held string, private privateState) (createRefusal, error) {
	next := mark.at(v.resourceType)
	if why, err := v.awaitParent(ctx, next, own, mark.ParentCreated); err != nil || !why.none() {
		return why, err
	}
	why, err := v.blockedBy(ctx, next, own, mark.Needs)
	takesOver := false
	if err == nil && why.none() && next.id != "" && next != own {
		takesOver, why, err = v.occupied(ctx, mark, held)
		if !takesOver && err == nil && mark.UID != "" && v.plannedReduction(ctx, private) {
			return lacks(next.target(), v.kind, next.id, createLookup{})
		}
	}
	if err != nil || !why.none() || takesOver {
		return why, err
	}
	return v.cannotCreate(ctx, mark, next)
}

// A planned takeover reduction names the destination UID. If it disappeared,
// the create would replan the reduction to null, invalidating the saved plan.
func (v nameView) plannedReduction(ctx context.Context, private privateState) bool {
	switch v.resourceType {
	case clusterResourceSuffix:
		shrink, _ := plannedShrinkKey.get(ctx, private)
		return shrink != ""
	case fileStoreResourceSuffix:
		decrease, _ := fileStoreDecreaseKey.get(ctx, private)
		return decrease != ""
	default:
		return false
	}
}

func (v nameView) awaitParent(ctx context.Context, next, own plannedID, planned bool) (createRefusal, error) {
	if !v.changesParent(next, own) {
		return createRefusal{}, nil
	}
	live, counts := v.meta.awaitReference(ctx, time.Now(), v.parentOf(next), planned, func(ctx context.Context) createLookup {
		return v.parentCheck.lookup(ctx, next)
	})
	if !counts {
		return createRefusal{}, nil
	}
	return lacks(next.target(), v.parentCheck.kind, next.parent, live)
}

// cannotCreate is why the platform wouldn't make the new object, whatever has
// its name.
func (v nameView) cannotCreate(ctx context.Context, mark replacementMark, next plannedID) (createRefusal, error) {
	if !mark.Unfit.none() {
		return mark.Unfit, nil
	}
	if v.unmetAtApply != nil && mark.Needs != "" {
		return v.unmetAtApply(ctx, next, mark.Needs)
	}
	return v.unmetBy(ctx, next, mark.Needs)
}

// recovered refuses to delete the row's own object if the plan saw it failed
// and it has come back since. held is the row's UID.
func (v nameView) recovered(ctx context.Context, mark replacementMark, held string) (createRefusal, error) {
	if !mark.Failed || held == "" || mark.UID != held {
		return createRefusal{}, nil
	}
	next := mark.at(v.resourceType)
	live := v.look(ctx, next)
	switch {
	case live.failed():
		return createRefusal{}, lookupError(live)
	case !live.found, live.uid != held, live.state == failedState, goingAway(live.state):
		return createRefusal{}, nil
	case live.state == "":
		return createRefusal{fmt.Sprintf("Could not confirm the state of the %s %q", v.kind, next.id),
			fmt.Sprintf("The platform returned no state for the %s. Plan again once the platform reports its state.", v.kind)}, nil
	}
	return createRefusal{fmt.Sprintf("The %s %q isn't `failed` any more", v.kind, next.id),
		fmt.Sprintf("The platform reports it as `%s`, so it changed since the plan. Nothing was deleted, and the row stays in state. Plan again before deleting it.", live.state)}, nil
}

// occupied rechecks the destination name immediately before deletion. held is
// the original object's UID. The same object can appear at the destination
// because a project's name excludes its region. The `there` result is false when creation
// is required, even if the plan previously found an object.
func (v nameView) occupied(ctx context.Context, mark replacementMark, held string) (there bool, why createRefusal, err error) {
	next := mark.at(v.resourceType)
	live := v.look(ctx, next)
	for live.found && !live.failed() && goingAway(live.state) && live.uid != held {
		if err = v.free(ctx, next); err != nil {
			return false, createRefusal{}, err
		}
		live = v.look(ctx, next)
	}
	switch {
	case live.failed():
		return false, createRefusal{}, lookupError(live)
	case !live.found, held != "" && live.uid == held:
		return false, createRefusal{}, nil
	}
	why, err = v.checkOccupant(ctx, mark, next, live)
	return true, why, err
}

func (v nameView) checkOccupant(ctx context.Context, mark replacementMark, next plannedID, live createLookup) (createRefusal, error) {
	switch {
	case !mark.describes(live):
		return v.unjudged(next.id, live), nil
	case !mark.Refused.none():
		return mark.Refused, nil
	case live.owner != "", extraReplacementTags(mark.TagKeys, live):
		return v.unjudged(next.id, live), nil
	case v.replacementHeldByAlias(mark, next, live):
		return heldAliasRefusal(v.kind, next.id), nil
	case v.settling(live):
		return v.unjudged(next.id, live), nil
	}
	if v.checkTakeoverState != nil {
		if err := v.checkTakeoverState(live); err != nil {
			return createRefusal{}, err
		}
	}
	now, err := v.settings(ctx, next, live, mark.Users)
	if err != nil {
		return createRefusal{}, err
	}
	if now != mark.Settings {
		return v.unjudged(next.id, live), nil
	}
	return v.checkReleases(ctx, next, live, mark.Releases)
}

func (v nameView) replacementHeldByAlias(mark replacementMark, next plannedID, live createLookup) bool {
	return mark.AliasTokenPlanner != "" && v.meta.aliasKeepsObject(live.uid, next.kind, mark.AliasTokenPlanner, "")
}

func (v nameView) checkReleases(ctx context.Context, next plannedID, live createLookup, hosts map[string]string) (createRefusal, error) {
	if v.unreleasable == nil || len(hosts) == 0 {
		return createRefusal{}, nil
	}
	return v.unreleasable(ctx, next, live, hosts)
}

// unjudged refuses an object that the plan didn't compare as it is now.
func (v nameView) unjudged(id string, live createLookup) createRefusal {
	return v.taken(id, fmt.Sprintf("The platform reports it as `%s`. It changed after the plan, or the plan couldn't compare it with the configuration. "+
		"If another resource supplies a value the plan couldn't see, apply that resource first with "+
		shellCommands("terraform apply -target='<dependency-address>'")+". Once the object is ready and every setting is known, run `terraform plan` again.", live.state))
}

func (v nameView) refuse(own plannedID, why createRefusal, ds *diag.Diagnostics) {
	ds.AddError(why.Summary, redactDiagnosticText(fmt.Sprintf("This replacement would delete the %s %q for a create that can't work. "+
		"So nothing was sent, and the row stays in state.\n\n%s", v.kind, own.id, why.Detail)))
}

func rowUIDOf(ctx context.Context, req resource.DeleteRequest) string {
	var public types.String
	if req.State.GetAttribute(ctx, path.Root("uid"), &public).HasError() {
		return heldUID(ctx, req.Private)
	}
	return cmp.Or(heldUID(ctx, req.Private), public.ValueString())
}
