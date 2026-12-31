package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// stops reports the delete half of a replacement whose create would be
// refused. It then sends nothing, and the row stays.
func (v nameView) stops(ctx context.Context, req resource.DeleteRequest, ds *diag.Diagnostics) bool {
	mark, replacing := replacementKey.get(ctx, req.Private)
	if !replacing {
		return false
	}
	next := mark.at(v.resourceType)
	own, _ := v.idIn(ctx, v.meta, req.State.GetAttribute)
	owner, platforms := "", false
	if v.ownedBy != "" {
		owner, platforms = platformOwner(ctx, v.ownedBy, v.ownedValue, req.State)
	}
	if platforms && (next == own || mark.ID == "") {
		// The tenant can neither delete it nor create it again.
		summary, detail := platformOwned(v.kind, createLookup{owner: owner, ownedBy: v.ownedBy}, own.id, v.importID(own))
		v.refuse(own, createRefusal{summary, detail}, ds)
		return true
	}
	held := rowUIDOf(ctx, req)
	changed, err := v.recovered(ctx, mark, held)
	if err == nil && !changed.none() {
		ds.AddError(changed.Summary, changed.Detail)
		return true
	}
	var why createRefusal
	if err == nil {
		why, err = v.inTheWay(ctx, mark, own, held)
	}
	switch {
	case err != nil:
		addAdvisedError(ds, fmt.Sprintf("Could not check whether the %s can be replaced", v.kind), fmt.Sprintf(
			"This replacement checks what the new %[1]s needs before it deletes the %[1]s %[2]q. Nothing was sent, and the row stays in state.", v.kind, own.id), err)
	case !why.none():
		v.refuse(own, why, ds)
	}
	return err != nil || !why.none()
}

// inTheWay is why the create half would be refused, as the platform is now.
func (v nameView) inTheWay(ctx context.Context, mark replacementMark, own plannedID, held string) (createRefusal, error) {
	next := mark.at(v.resourceType)
	if !mark.ParentCreated {
		if why, err := v.unmetParent(ctx, next, own); err != nil || !why.none() {
			return why, err
		}
	}
	why, err := v.blockedBy(ctx, next, own, mark.Needs)
	takesOver := false
	if err == nil && why.none() && next.id != "" && next != own {
		takesOver, why, err = v.occupied(ctx, mark, held)
	}
	if err != nil || !why.none() || takesOver {
		return why, err
	}
	return v.cannotCreate(ctx, mark, next)
}

// cannotCreate is why the platform wouldn't make the new object, whatever has
// its name.
func (v nameView) cannotCreate(ctx context.Context, mark replacementMark, next plannedID) (createRefusal, error) {
	if !mark.Unfit.none() {
		return mark.Unfit, nil
	}
	if v.unmetAtApply != nil && mark.Needs != "" {
		if why, err := v.unmetAtApply(ctx, next, mark.Needs); err != nil || !why.none() {
			return why, err
		}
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
	}
	return createRefusal{fmt.Sprintf("The %s %q isn't `failed` any more", v.kind, next.id),
		fmt.Sprintf("The platform reports it as `%s`, so it changed since the plan. Nothing was deleted, and the row stays in state. Plan again before deleting it.", live.state)}, nil
}

// occupied rechecks the destination name immediately before deletion. held is
// the original object's UID. The same object can appear at the destination
// because a project's name excludes its region. there is false when creation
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
	case !mark.describes(live):
		return true, v.unjudged(next.id, live), nil
	case !mark.Refused.none():
		return true, mark.Refused, nil
	case v.settling(live):
		return true, v.unjudged(next.id, live), nil
	}
	now, err := v.settings(ctx, next, live, mark.Users)
	if err != nil {
		return true, createRefusal{}, err
	}
	if now != mark.Settings {
		return true, v.unjudged(next.id, live), nil
	}
	why, err = v.checkReleases(ctx, next, live, mark.Releases)
	return true, why, err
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
		"Once it's ready, plan again to see what this configuration can do with it.", live.state))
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
