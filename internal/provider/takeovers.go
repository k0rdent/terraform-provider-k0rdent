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
	// oldCountKey tells a delete that leaveObjectKey is from an earlier command.
	oldCountKey = privateKey[bool]{"leave_object_old", "that an earlier refresh counted the rows"}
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
		m.takeovers.end(mark, !resp.State.Raw.IsNull())
	}
}

// endCreate ends a create's takeover and then its search, so a delete that waits
// always sees one or the other.
func (m *Meta) endCreate(ctx context.Context, looks *search, resp *resource.CreateResponse) {
	m.endTakeover(ctx, resp)
	looks.end(resp.Diagnostics.HasError())
}

// startDelete allows a delete when no other row has a claim on the object. If
// another row owns it, Terraform drops this row without sending a request. A
// create that takes the object over, or that is still looking for it, is waited
// out, for as long as the delete's own timeout. One that doesn't end or fails, or an unconfirmed count of other rows, blocks
// deletion and keeps this row in state.
func (m *Meta) startDelete(ctx context.Context, kind string, held deleteIdentity, req resource.DeleteRequest, resp *resource.DeleteResponse) (done func(), ours bool) {
	mark, _ := takenOverKey.get(ctx, req.Private)
	leave, _ := leaveObjectKey.get(ctx, req.Private)
	old, _ := oldCountKey.get(ctx, req.Private)
	wait, cancel := m.takeoverWait(ctx)
	defer cancel()
	object := deletedObject{uid: held.uid, at: held.at}
	done, fate := m.takeovers.startDelete(object, mark)
	for fate == beingTaken {
		if fate = m.takeovers.settle(wait, object, mark); fate != nothingTaken {
			break
		}
		done, fate = m.takeovers.startDelete(object, mark)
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
	case beingTaken, takeoverFailed:
		// A plan without a refresh couldn't tell that another row got the object.
		resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, max(leave, 1))...)
		resp.Diagnostics.Append(oldCountKey.set(ctx, resp.Private, true)...)
		addBeingTakenError(kind, held.id, fate == takeoverFailed, &resp.Diagnostics)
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

func addBeingTakenError(kind, id string, failed bool, diags *diag.Diagnostics) {
	why := "that create is still looking for it or taking it over"
	if failed {
		why = "that create failed before it had taken it over"
	}
	diags.AddError("The "+kind+" is moving to another address", redactDiagnosticText(fmt.Sprintf(
		"This run also creates another address for the %s %q, and %s. "+
			"Nothing was deleted, and the row stays in state until it's certain that the other address has the object. "+
			"Apply again. If you renamed the resource, add a `moved` block first.", kind, id, why)))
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
			"No state was recorded. Apply again. If you renamed the resource, add a `moved` block to keep the object.", kind, id)))
}

func takeoverStoppedSummary(kind string) string {
	return "Could not finish taking over the " + kind
}
