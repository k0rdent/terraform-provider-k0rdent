package provider

import (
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

// startDelete allows a delete when no other row has a claim on the object. If
// another row owns it, Terraform drops this row without sending a request. A
// pending takeover or an unconfirmed count of other rows blocks deletion and
// keeps this row in state.
func (m *Meta) startDelete(ctx context.Context, kind string, held deleteIdentity, req resource.DeleteRequest, resp *resource.DeleteResponse) (done func(), ours bool) {
	mark, _ := takenOverKey.get(ctx, req.Private)
	leave, _ := leaveObjectKey.get(ctx, req.Private)
	old, _ := oldCountKey.get(ctx, req.Private)
	done, fate := m.takeovers.startDelete(held.uid, mark)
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
		addBeingTakenError(kind, held.id, &resp.Diagnostics)
	default:
		resp.Diagnostics.AddWarning("The replacement adopted the same object", redactDiagnosticText(fmt.Sprintf(
			"This run's replacement, or another address, now holds the %s %q. The provider dropped this copy from state and sent no delete. "+
				"To replace the object, use a new `create_token`, and a new `id` if you set one.", kind, held.id)))
	}
	return func() {
		// The delete callback has already been called.
	}, false
}

func addBeingTakenError(kind, id string, diags *diag.Diagnostics) {
	diags.AddError("The "+kind+" is moving to another address", redactDiagnosticText(fmt.Sprintf(
		"This run also creates another address for the %s %q, and that create is still taking it over. "+
			"Nothing was deleted, and the row stays in state until it's certain that the other address has the object. "+
			"Apply again. If you renamed the resource, add a `moved` block first.", kind, id)))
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
