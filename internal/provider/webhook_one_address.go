package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// webhookAddress is a subscription in the plans of one walk. It has no name, so
// its UUID is what two addresses can share.
func webhookAddress(id string) plannedID {
	return plannedID{kind: webhookSubscriptionResourceSuffix, id: id}
}

// keeps reports whether a row that this walk planned stays bound to id.
func (p *plannedIDs) keeps(id plannedID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.use(id).kept
}

// planNewWebhookAddress records a planned create. adopted identifies the live
// subscription to take over, or is "". If two new addresses target the same
// subscription, planning warns because apply can reject the second create. If
// an unchanged row already holds the subscription, planning must reject the
// new address because apply skips unchanged rows.
func (r *webhookSubscriptionResource) planNewWebhookAddress(ctx context.Context, private privateState, adopted string, ds *diag.Diagnostics) {
	if r.meta == nil {
		return
	}
	// The create half of a replacement also ends the plan of the row it replaces.
	address, replaced := webhookAddress(adopted), heldUID(ctx, private)
	if prior, met := r.meta.plannedIDs.remembered(replaced); met && !prior.replaced {
		r.meta.refuseAliasReplacement(ctx, heldRow{plannedID: prior.at, uid: replaced}, ds)
	}
	shared := r.meta.plannedIDs.create(address, replaced)
	at, beside := r.meta.plannedIDs.replacesBeside(replaced)
	switch {
	case beside:
		addTwoRowsError(heldRow{plannedID: at, uid: replaced}, ds)
	case adopted == "" || !shared:
	case r.meta.plannedIDs.keeps(address):
		addHeldWebhookError(adopted, ds)
	default:
		ds.AddAttributeWarning(path.Root(adoptUIDAttribute), twoWebhookAdoptions, twoWebhookAdoptionsDetail(adopted))
	}
}

// planWebhookRow records the plan of a row, as planOneAddress does for the
// kinds with a name.
func (r *webhookSubscriptionResource) planWebhookRow(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	uid := rowUID(ctx, req, &resp.Diagnostics)
	if r.meta == nil || uid == "" || resp.Diagnostics.HasError() {
		return
	}
	mark, _ := takenOverKey.get(ctx, req.Private)
	row := heldRow{plannedID: webhookAddress(uid), uid: uid, mark: mark}
	resp.Diagnostics.Append(restoreUID(ctx, uid, resp.Private)...)
	var conflict rowConflict
	if resp.Plan.Raw.IsNull() {
		recorded := r.meta.recordedOtherRows(ctx, req.Private)
		var leave int
		leave, conflict = r.meta.plannedIDs.drop(uid, mark, recorded)
		resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, leave)...)
		if conflict == noConflict && leave == 0 {
			warnSharedGoes(ctx, req, row, &resp.Diagnostics)
			r.meta.warnAliasDelete(ctx, row, aliasDrops, &resp.Diagnostics)
		}
	} else {
		conflict = r.meta.plannedIDs.row(row.plannedID, uid, mark, true)
		r.meta.rememberAliasRow(ctx, row, goingRow{at: row.plannedID})
		r.meta.warnAliasDelete(ctx, row, aliasKeeps, &resp.Diagnostics)
	}
	r.meta.markOldCount(ctx, uid, resp)
	if conflict == sharedID {
		addHeldWebhookError(uid, &resp.Diagnostics)
		return
	}
	addRowConflict(conflict, row, &resp.Diagnostics)
	if !resp.Plan.Raw.IsNull() {
		r.meta.plannedIDs.showsItself(ctx, row.uid, row.mark)
	}
}

// adoptsAlone lets the first create of an apply take a subscription over, and
// refuses every other one. A plan can miss the second address, if its
// `adopt_uid` wasn't known yet.
func (r *webhookSubscriptionResource) adoptsAlone(id string, ds *diag.Diagnostics) bool {
	if _, taken := r.meta.caches.adoptedWebhooks.LoadOrStore(id, struct{}{}); taken || r.meta.plannedIDs.keeps(webhookAddress(id)) {
		ds.AddAttributeError(path.Root(adoptUIDAttribute), twoWebhookAdoptions, "Nothing was sent for this address. "+twoWebhookAdoptionsDetail(id))
		return false
	}
	return true
}

const twoWebhookAdoptions = "Two addresses adopt one webhook subscription"

func twoWebhookAdoptionsDetail(id string) string {
	return fmt.Sprintf("Another address in this configuration also has `adopt_uid` for subscription %s. "+
		"Both would manage one subscription, and removing either would delete it. Apply lets only one of them take it over and refuses the other. "+
		"If `terraform state list` shows one of the two addresses, keep that one, because removing it would delete the subscription. If it shows neither, keep either one. "+
		"Remove the other address, or give it another `url` or `event_types` and no `adopt_uid`.", id)
}

func addHeldWebhookError(id string, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root(adoptUIDAttribute), "Another address already manages this webhook subscription",
		fmt.Sprintf("A row in this state holds subscription %s, and a new address takes the same one over with `adopt_uid`. "+
			"Both would manage one subscription, and removing either would delete it. This plan was refused.\n\n"+
			"Keep the address that already holds it in the state, because removing that one would delete the subscription. "+
			shellCommands("terraform state show '<address>'")+" prints the `id` that an address holds. "+
			"Take `adopt_uid` out of the other address, and remove that address if it's new. "+
			"If you renamed the resource, remove the old block and `adopt_uid` instead, and add a `moved` block from the old address to the new one.\n\n"+refusedDestroyAdvice, id))
}
