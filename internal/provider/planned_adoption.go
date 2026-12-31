package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A new address that names an object in `adopt_uid` finds it only at the
// object's own ID. With another ID the create makes a new object, and if the
// same plan removes or replaces the object's old address, the apply deletes the
// object that the configuration asked to keep. The delete can end before the
// create starts, so only the plan can see both in time.

// planAdoption compares a new address with the rows that this plan removes.
func planAdoption(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, kind string, next plannedID, placed bool) {
	if deletesReplaced(ctx) || !choosesID(req) {
		return
	}
	uid := configuredAdoptUID(ctx, req.Config, &resp.Diagnostics).ValueString()
	if uid == "" || uid == heldUID(ctx, req.Private) {
		return // The second is a replacement at one address, which its plan shows.
	}
	by := namedCreate{at: next, placed: placed}
	if row, goes := meta.plannedIDs.adopts(uid, by); goes {
		addMissedAdoption(row, by, uid, &resp.Diagnostics)
	}
	report := aliasAdopts
	if !placed {
		report, next = aliasAdoptsUnknown, plannedID{kind: kind}
	}
	if meta.aliasPlan(ctx, uid, next, report, aliasGivesUp) != 0 {
		addAliasAdoption(uid, false, placed, &resp.Diagnostics)
	}
}

// planAdoptedRowGoes compares a row that this plan removes with the new addresses.
func planAdoptedRowGoes(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, row heldRow) {
	if deletesReplaced(ctx) || !hasAdoptUID(req) {
		return
	}
	planRowGoes(ctx, row.uid, goingRowOf(ctx, req, resp, row), resp, meta)
}

func planAdoptedRowStays(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, row heldRow) {
	meta.rememberAliasRow(ctx, row, goingRowOf(ctx, req, resp, row))
}

// planAdoptedRowReplaced does the same for a row that this plan replaces. An
// apply plans only the create of a replacement, so it finds no row here.
func planAdoptedRowReplaced(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta) {
	uid := heldUID(ctx, req.Private)
	if row, met := meta.plannedIDs.remembered(uid); met {
		if !row.replaced {
			meta.refuseAliasReplacement(ctx, heldRow{plannedID: row.at, uid: uid}, &resp.Diagnostics)
		}
		if hasAdoptUID(req) {
			row.replaced = true
			planRowGoes(ctx, uid, row, resp, meta)
		}
	}
}

func goingRowOf(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, row heldRow) goingRow {
	var own types.String
	if hasAdoptUID(req) {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(adoptUIDAttribute), &own)...)
	}
	return goingRow{at: row.plannedID, leftover: own.ValueString() == row.uid}
}

func planRowGoes(ctx context.Context, uid string, going goingRow, resp *resource.ModifyPlanResponse, meta *Meta) {
	for _, by := range meta.plannedIDs.goes(uid, going) {
		addMissedAdoption(going, by, uid, &resp.Diagnostics)
	}
	if match := meta.aliasPlan(ctx, uid, going.at, aliasGivesUp, aliasAdopts, aliasAdoptsUnknown); match != 0 {
		addAliasAdoption(uid, going.replaced, match == aliasAdopts, &resp.Diagnostics)
	}
}

func addAliasAdoption(uid string, replacementPlan, placed bool, ds *diag.Diagnostics) {
	at := path.Root(adoptUIDAttribute)
	warning, refusal := "This plan deletes the object in `adopt_uid`", "This plan would delete the object in `adopt_uid`"
	lookup := "and looks for it at a different ID or scope. Applying this plan deletes the existing object."
	if !placed {
		warning, refusal = "This plan can delete the object in `adopt_uid`", "This plan may delete the object in `adopt_uid`"
		lookup = "but its ID or scope is known only during apply. The apply can delete the existing object before it knows where to look."
	}
	detail := redactDiagnosticText(fmt.Sprintf("This plan removes or replaces the address that holds UID %q. The new address under a different provider alias names that UID in `adopt_uid` %s "+
		"To keep it, give the new address the old address's `id`, scope, and `create_token`, and add a `moved` block from the old address to the new one. "+
		"If this plan replaces the old address, first give that resource block a different address. Plan again before applying.", uid, lookup))
	if replacementPlan {
		// Core discards warnings from the second plan of a replacement. Only
		// this planning walk has seen its old row, so this can't stop an apply.
		ds.AddAttributeError(at, refusal, detail+"\n\n"+refusedDestroyAdvice)
		return
	}
	ds.AddAttributeWarning(at, warning, detail)
}

func hasAdoptUID(req resource.ModifyPlanRequest) bool {
	_, has := req.State.Schema.GetAttributes()[adoptUIDAttribute]
	return has
}

// choosesID reports whether the configuration can choose the ID of a kind that
// has `adopt_uid`. If the platform chooses it, the UID alone finds the object.
func choosesID(req resource.ModifyPlanRequest) bool {
	id, has := req.Plan.Schema.GetAttributes()["id"]
	return has && hasAdoptUID(req) && (id.IsOptional() || id.IsRequired())
}

func addMissedAdoption(row goingRow, by namedCreate, uid string, diags *diag.Diagnostics) {
	if by.placed && by.at == row.at {
		return
	}
	at, kind := path.Root(adoptUIDAttribute), ResourceName(row.at.kind)
	change, move := "removes the address of", "Then add a `moved` block from the old address to the new one."
	if row.replaced {
		change, move = "replaces", "Then give the resource block at the old address another name, and add a `moved` block from the old address to the new one."
	}
	advice := fmt.Sprintf("To keep the object, give the new address the `id` %q%s and the `create_token` that the old address has. %s\n\n"+
		"To delete the object and create another one, remove `adopt_uid` from the new address.", row.at.id, otherScope(row.at, by), move)
	if !by.placed {
		diags.AddAttributeWarning(at, "This plan can delete the object in `adopt_uid`", redactDiagnosticText(fmt.Sprintf(
			"This plan %s the `%s` %q and creates a new address that names its UID, %q, in `adopt_uid`. "+
				"The plan doesn't know yet where the new address looks for the object. The apply can delete the object before that.\n\n%s",
			change, kind, row.at.id, uid, advice)))
		return
	}
	what := fmt.Sprintf("This plan %s the `%s` %q and creates a new address with the `id` %q that names its UID, %q, in `adopt_uid`. "+
		"The new address doesn't find the object there. The apply would delete the object and create another one.",
		change, kind, row.at.id, by.at.id, uid)
	if row.leftover {
		diags.AddAttributeWarning(at, "This plan deletes the object in `adopt_uid`", redactDiagnosticText(what+"\n\n"+advice))
		return
	}
	diags.AddAttributeError(at, "This plan would delete the object in `adopt_uid`",
		redactDiagnosticText(what+" This plan was refused.\n\n"+advice+"\n\n"+refusedDestroyAdvice))
}

// otherScope names the parts of the object's place that the new address has
// differently.
func otherScope(at plannedID, by namedCreate) string {
	if !by.placed {
		return ""
	}
	out := ""
	for _, part := range []struct{ name, want, has string }{
		{nameRegion, at.region, by.at.region},
		{nameProject, at.project, by.at.project},
		{"parent", at.parent, by.at.parent},
	} {
		if part.want != part.has {
			out += fmt.Sprintf(", the %s %q", part.name, part.want)
		}
	}
	return out
}
