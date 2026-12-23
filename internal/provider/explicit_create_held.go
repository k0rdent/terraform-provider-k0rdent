package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

// explicitID is a configured ID whose create token lets a create adopt the
// object that already has it. Only clusters, networks and security groups do.
type explicitID struct {
	scope derivedIDScope
	id    string
}

// slot qualifies the ID, because another project or resource type can use the
// same one for a different object.
func (e explicitID) slot() string {
	return fmt.Sprintf("%s/%s/%s/%s", e.scope.resourceType, e.scope.target.region, e.scope.target.project, e.id)
}

func explicitIDIn(ctx context.Context, meta *Meta, resourceType string, get func(context.Context, path.Path, any) diag.Diagnostics) (explicitID, bool) {
	var id, region, project types.String
	if get(ctx, path.Root("id"), &id).HasError() || get(ctx, path.Root(nameRegion), &region).HasError() ||
		get(ctx, path.Root(nameProject), &project).HasError() {
		return explicitID{}, false
	}
	target, known := knownTarget(meta, region, project)
	return explicitID{derivedIDScope{target, resourceType}, id.ValueString()}, known && id.ValueString() != ""
}

// tracksExplicitIDs reports whether a Terraform or OpenTofu process started
// the provider for one operation. An embedded provider can outlive many, so a
// second plan of an ID there doesn't show a second address.
func tracksExplicitIDs(meta *Meta) bool {
	return meta != nil && meta.derivedIDs != nil && meta.derivedIDs.run != nil
}

// planExplicitID refuses a plan that leaves one ID at two addresses when it
// creates either of them. Only this plan can protect a saved plan, whose apply
// never shows the provider an unchanged row. A row this plan keeps is also
// recorded for the apply, which other provider aliases and IDs unknown until
// then need.
func planExplicitID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, resourceType string) {
	if !tracksExplicitIDs(meta) {
		return
	}
	uid := heldUID(ctx, req.Private)
	var prior, next explicitID
	var had, has bool
	if !req.State.Raw.IsNull() {
		if uid == "" {
			return // A replacement plans again as a create, which counts it.
		}
		prior, had = explicitIDIn(ctx, meta, resourceType, req.State.GetAttribute)
	}
	if !resp.Plan.Raw.IsNull() {
		next, has = explicitIDIn(ctx, meta, resourceType, resp.Plan.GetAttribute)
	}
	keeps := had && has && prior == next
	switch {
	case keeps:
		meta.holdExplicitID(next, uid, &resp.Diagnostics)
	case had:
		meta.releaseExplicitID(prior, uid, &resp.Diagnostics)
	case has && uid != "":
		// Terraform passes private data without state only for the create half
		// of a replacement, which the row's own plan already counted.
		meta.releaseExplicitID(next, uid, &resp.Diagnostics)
		return
	}
	if has && (keeps || createsExplicitID(ctx, req, resp)) && meta.heldPlans.place(next.slot(), !keeps) {
		addSharedExplicitIDError(next, "This plan was refused.\n\n"+refusedDestroyAdvice, &resp.Diagnostics)
	}
}

func createsExplicitID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	var id types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("id"), &id)...)
	return !id.IsNull() && !configuredCreateToken(ctx, req.Config, &resp.Diagnostics).IsNull()
}

func addSharedExplicitIDError(e explicitID, outcome string, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "Two addresses use the same ID",
		fmt.Sprintf("The `%s` ID %q is already used by another address in this state, or by one this run also creates. "+
			"With the same `create_token`, both addresses would manage one object, and removing either would delete it. "+
			"Give each address its own `id` and `create_token`, or remove one of them. "+
			"If you renamed the resource, use a `moved` block. %s", ResourceName(e.scope.resourceType), e.id, outcome))
}

// holdExplicitID records a kept row for every provider of this run. An ID
// already recorded stays as it is, since it stops a second create either way.
func (m *Meta) holdExplicitID(e explicitID, uid string, ds *diag.Diagnostics) {
	reservation := openCreatingReservation(m, e.slot())
	if _, err := reservation.swap(createrun.Creation{}, createrun.Creation{UID: uid, Receipt: "held"}); err != nil {
		ds.AddWarning("Could not record an ID held in state", err.Error())
	}
}

// releaseExplicitID lets this run create the ID again, because the row that
// holds it is deleted or replaced.
func (m *Meta) releaseExplicitID(e explicitID, uid string, ds *diag.Diagnostics) {
	for _, id := range []string{e.slot(), e.id} {
		reservation := openCreatingReservation(m, id)
		current, err := reservation.read()
		if err == nil && current.UID == uid && (id != e.id || current.Receipt == explicitIDReceipt) {
			_, err = reservation.swap(current, createrun.Creation{})
		}
		if err != nil {
			ds.AddWarning("Could not release an ID held in state", err.Error())
		}
	}
}

// reserveExplicitCreate refuses a create of an ID that a kept row holds or
// that this run creates at another address. The caller runs settle once the
// create is over. Without the shared store the check covers this provider
// alone, so a machine that can't open the store can still create.
func reserveExplicitCreate(ctx context.Context, scope scopedCreateTarget, key createKey, resp *resource.CreateResponse) (settle func(), ok bool) {
	e := explicitID{derivedIDScope{scope.target, scope.resourceType}, key.id}
	if key.derived || !key.durableToken || !tracksExplicitIDs(scope.meta) {
		return func() { /* Nothing was reserved, so there is nothing to settle. */ }, true
	}
	reservation := openCreatingReservation(scope.meta, e.slot())
	pending := pendingDerivedCreate{reservation: reservation, receipt: "creating"}
	reserved, err := reservation.swap(createrun.Creation{}, createrun.Creation{Receipt: pending.receipt})
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Could not check whether another address uses the ID",
			"No create request was sent. "+err.Error())
		return nil, false
	}
	if !reserved {
		addSharedExplicitIDError(e, "No create request was sent.", &resp.Diagnostics)
		return nil, false
	}
	derived, ok := e.reserveDerived(scope.meta, key.token, &resp.Diagnostics)
	if !ok {
		pending.release(&resp.Diagnostics)
		return nil, false
	}
	return func() {
		if resp.State.Raw.IsNull() {
			derived.release(&resp.Diagnostics)
			pending.release(&resp.Diagnostics)
			return
		}
		var confirmed diag.Diagnostics // A create that failed can still leave a row.
		derived.confirm(heldUID(ctx, resp.Private), &confirmed)
		pending.confirm(heldUID(ctx, resp.Private), &confirmed)
		resp.Diagnostics.Append(confirmed...)
	}, true
}

// explicitIDReceipt marks an ID that its token derives as reserved by an
// address that sets it, so only that address's delete releases it.
const explicitIDReceipt = "explicit"

// reserveDerived also reserves an ID that is what its token derives, as a
// create without an `id` does. An address that leaves `id` out would otherwise
// share the object with one that sets it.
func (e explicitID) reserveDerived(meta *Meta, token string, ds *diag.Diagnostics) (pendingDerivedCreate, bool) {
	reservation := openCreatingReservation(meta, e.id)
	if e.id != e.scope.derive(token) || reservation.unshared != nil {
		return pendingDerivedCreate{}, true
	}
	reserved, err := reservation.swap(createrun.Creation{}, createrun.Creation{Receipt: explicitIDReceipt})
	return pendingDerivedCreate{reservation: reservation, receipt: explicitIDReceipt},
		reportDerivedReservation(e.scope.resourceType, e.id, !reserved, err, ds)
}
