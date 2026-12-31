package provider

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

var (
	// takenOverKey identifies the row that took ownership. The mark starts
	// with a timestamp so the later row has the greater mark.
	takenOverKey = privateKey[string]{"taken_over", "the mark of the takeover"}
	// leaveObjectKey records how many other rows must release this object
	// before deleting this row can remove it.
	leaveObjectKey = privateKey[int]{"leave_object", "that another row has the object"}
	// sharedObjectKey records that a refresh met another row for the object. The
	// walk that plans a destroy refreshes nothing, and with `-target` it may not
	// meet that row at all.
	sharedObjectKey = privateKey[bool]{"shared_object", "that two rows have the object"}
	// oldCountKey tells a delete that leaveObjectKey is from an earlier command.
	oldCountKey = privateKey[bool]{"leave_object_old", "that an earlier refresh counted the rows"}
	// readByKey names the command that last refreshed a row with leaveObjectKey or
	// movingKey.
	readByKey = privateKey[string]{"read_by", "which command refreshed the row"}
	// movingKey marks a row whose delete stopped because its object was moving to
	// another address. No refresh clears it, so the next plan can refuse to repeat
	// that delete. It means nothing while the row keeps its address and ID.
	movingKey = privateKey[bool]{"moving", "that the object was moving to another address"}
	// movingDeposedKey says that the moving row is a deposed copy. Terraform plans
	// its delete again during the apply, so that delete can't be told to stop.
	movingDeposedKey = privateKey[bool]{"moving_deposed", "that the row of the moving object is a deposed copy"}
	// movingRemovedKey marks the planned delete of a moving row that an apply
	// removes. Terraform refreshes such a row and plans its delete in one walk.
	// The walk that plans a destroy refreshes nothing, and neither does a plan
	// with `-refresh=false`.
	movingRemovedKey = privateKey[bool]{"moving_removed", "that an apply removes a row whose object was moving"}
)

// take begins the takeover of uid for a new row, and marks that row. It reports
// false while this process deletes the object for another row. The create ends
// it with endTakeover.
func (t *takeovers) take(ctx context.Context, uid string, private privateWriter, diags *diag.Diagnostics) bool {
	if t == nil || uid == "" {
		return true
	}
	mark := time.Now().UTC().Format("20060102T150405.000000000") + "-" + rand.Text()
	if !t.begin(uid, mark) {
		return false
	}
	diags.Append(takenOverKey.set(ctx, private, mark)...)
	return true
}

// endTakeover is the last step of a create. From here on the row it saved has
// the object, or the object is free again.
func (m *Meta) endTakeover(ctx context.Context, resp *resource.CreateResponse) {
	if m == nil || m.takeovers == nil {
		return
	}
	if mark, _ := takenOverKey.get(ctx, resp.Private); mark != "" {
		m.takeovers.end(mark, !resp.State.Raw.IsNull(), m.failedCreates)
	}
}

// endCreate ends a create's takeover and then its search, so a delete that waits
// always sees one or the other.
func (m *Meta) endCreate(ctx context.Context, looks *search, resp *resource.CreateResponse) {
	m.endTakeover(ctx, resp)
	if resp.Diagnostics.HasError() {
		looks.fail(m.failedCreates)
		return
	}
	looks.end()
}

// startDelete allows a delete when no other row has a claim on the object. If
// another row owns it, Terraform drops this row without sending a request. A
// create that takes the object over, or that is still looking for it, is waited
// out, for as long as the delete's own timeout. One that doesn't end, one that
// failed at any time in this apply, or an unconfirmed count of other rows blocks
// deletion and keeps this row in state.
func (m *Meta) startDelete(ctx context.Context, kind string, held deleteIdentity, req resource.DeleteRequest, resp *resource.DeleteResponse) (done func(), ours bool) {
	mark, _ := takenOverKey.get(ctx, req.Private)
	leave, _ := leaveObjectKey.get(ctx, req.Private)
	old, _ := oldCountKey.get(ctx, req.Private)
	wait, cancel := m.takeoverWait(ctx)
	defer cancel()
	object := deletedObject{uid: held.uid, at: held.at, deposed: m.plannedIDs.replanned(held.uid)}
	if removed, _ := movingRemovedKey.get(ctx, req.Private); removed && leave == 0 && m.takeovers.unclaimed(object, mark, m.failedCreates) {
		resp.Diagnostics.Append(movingKey.set(ctx, resp.Private, true)...)
		addMovingRemovedError(kind, held.id, &resp.Diagnostics)
		return func() {
			// No delete was registered.
		}, false
	}
	done, fate := m.takeovers.startDelete(object, mark, m.failedCreates)
	for fate == beingTaken && m.takeovers.await(wait, object) {
		done, fate = m.takeovers.startDelete(object, mark, m.failedCreates)
	}
	if fate == goesOut {
		fate = m.plannedIDs.deletes(held.uid, leave, old)
	}
	if fate == goesOut {
		return done, true
	}
	done()
	switch fate {
	case cannotTell:
		addOldCountError(kind, held.id, &resp.Diagnostics)
	case beingTaken:
		// A plan without a refresh couldn't tell that another row got the object.
		resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, max(leave, 1))...)
		resp.Diagnostics.Append(oldCountKey.set(ctx, resp.Private, true)...)
		fallthrough
	case takeoverFailed:
		resp.Diagnostics.Append(movingKey.set(ctx, resp.Private, true)...)
		advice := keepObjectAdvice
		if held.deposedAdvice != "" && object.deposed {
			resp.Diagnostics.Append(movingDeposedKey.set(ctx, resp.Private, true)...)
			advice = held.deposedAdvice
		}
		addBeingTakenError(kind, held.id, advice, fate == takeoverFailed, &resp.Diagnostics)
	default:
		resp.Diagnostics.AddWarning("The replacement adopted the same object", redactDiagnosticText(fmt.Sprintf(
			"This run's replacement, or another address, now holds the %s %q. The provider dropped this copy from state and sent no delete. "+
				"To replace the object, use a new `create_token`, and a new `id` if you set one.", kind, held.id)))
	}
	return func() {
		// The delete callback has already been called.
	}, false
}

// takeoverWait bounds the wait of a kind whose delete has no timeout.
func (m *Meta) takeoverWait(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, bounded := ctx.Deadline(); bounded {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, cmp.Or(m.Wait.Timeout, DefaultOperationTimeout))
}

// keepObjectAdvice keeps the object of a row that stays in state after its move
// to another address stopped. Both steps work whether or not the new address
// has a row, except where they say so.
var keepObjectAdvice = "To keep the object, don't apply this configuration as it is. " +
	"If you renamed the resource and only its old address is in the state, add a `moved` block from the old address to the new one, then apply. " +
	"In every other case, take the old address out of the state, then apply. " +
	"The new address has the object by then, or takes it over with its `create_token` or `adopt_uid`:\n\n" +
	shellCommands("    terraform state rm '<old address>'\n    terraform apply") + "\n\n" +
	"In a counted list, first do that for every address whose ID the configuration now gives to another address."

func addBeingTakenError(kind, id, advice string, failed bool, diags *diag.Diagnostics) {
	why := "that create is still looking for it or taking it over"
	if failed {
		why = "that create failed or ended without taking it over"
	}
	diags.AddError("The "+kind+" is moving to another address", redactDiagnosticText(fmt.Sprintf(
		"This run also creates another address for the %s %q, and %s. "+
			"Nothing was deleted, and the row stays in state."+
			"\n\n%s", kind, id, why, advice)))
}

var deleteMovingAdvice = "To delete the object, even if the new address has it by now, run this and check its plan before you confirm it:\n\n" +
	shellCommands("    terraform destroy -target='<old address>'")

// addMovingRemovedError stops a delete that repeats the one an earlier apply
// stopped. The create that takes the object over may not have started yet.
func addMovingRemovedError(kind, id string, diags *diag.Diagnostics) {
	diags.AddError("The "+kind+" may still be moving to another address", redactDiagnosticText(fmt.Sprintf(
		"An earlier apply kept this row of the %s %q, because the object hadn't safely reached its new address. "+
			"This apply was going to remove the row, but the provider can't tell whether another address still has to take the object over. "+
			"Nothing was deleted, and the row stays in state. If this apply gave the object to the new address, applying again finishes the move.\n\n"+keepObjectAdvice+"\n\n"+deleteMovingAdvice, kind, id)))
}

func addOldCountError(kind, id string, diags *diag.Diagnostics) {
	diags.AddError("Another address may hold the "+kind, redactDiagnosticText(fmt.Sprintf(
		"An earlier refresh found the %s %q at two addresses. This delete was planned without a new count, "+
			"so the provider can't tell whether the other address still has it. Nothing was deleted, and the row stays in state. "+
			"Run the command again, without `-refresh=false` if you set that. For a saved plan, make a new plan.", kind, id)))
}

func addDeletedElsewhere(kind, id string, diags *diag.Diagnostics) {
	diags.AddError(takeoverStoppedSummary(kind), redactDiagnosticText(fmt.Sprintf(
		"The provider found the %s %q by `create_token` or `adopt_uid`, but this run also deletes it for another address. "+
			"No state was recorded. Once the delete has finished, the next apply creates a new one. "+
			"If the delete failed too, the object can still be there.\n\n"+keepObjectAdvice, kind, id)))
}

func takeoverStoppedSummary(kind string) string {
	return "Could not finish taking over the " + kind
}
