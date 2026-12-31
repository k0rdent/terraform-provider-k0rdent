package provider

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type readsAttribute func(context.Context, path.Path, any) diag.Diagnostics

// addressedKind is a resource type, with the attributes that qualify its ID.
type addressedKind struct {
	resourceType, project, parent string
}

func (k addressedKind) idIn(ctx context.Context, meta *Meta, get readsAttribute) (plannedID, bool) {
	var id types.String
	if get(ctx, path.Root("id"), &id).HasError() || id.ValueString() == "" {
		return plannedID{}, false
	}
	at, known := k.placeIn(ctx, meta, get)
	at.id = id.ValueString()
	return at, known
}

// placeIn is idIn without the ID.
func (k addressedKind) placeIn(ctx context.Context, meta *Meta, get readsAttribute) (plannedID, bool) {
	var region, project, parent types.String
	diags := get(ctx, path.Root(nameRegion), &region)
	diags.Append(get(ctx, path.Root(k.project), &project)...)
	if k.parent != "" {
		diags.Append(get(ctx, path.Root(k.parent), &parent)...)
	}
	if diags.HasError() || parent.IsUnknown() {
		return plannedID{}, false
	}
	target, known := knownTarget(meta, region, project)
	return plannedID{kind: k.resourceType, region: target.region, project: target.project,
		parent: parent.ValueString()}, known
}

// planOneAddress rejects duplicate creates and creates that reuse an ID
// another address keeps. A replacement can keep its ID, whether configured or
// derived. With create_before_destroy and the same token, the create then takes
// the object over, and the delete leaves it (see takeovers).
func planOneAddress(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, kind addressedKind) {
	if meta == nil || resp.Diagnostics.HasError() {
		return
	}
	next, has := kind.plannedIn(ctx, meta, resp.Plan)
	if req.State.Raw.IsNull() {
		if has {
			planCreatedID(ctx, req, resp, meta, next, heldUID(ctx, req.Private))
		}
		return
	}
	prior, had := kind.idIn(ctx, meta, req.State.GetAttribute)
	if had {
		meta.plannedIDs.reached(prior)
	}
	row := heldRow{plannedID: prior, uid: rowUID(ctx, req, &resp.Diagnostics)}
	if !had || row.uid == "" || resp.Diagnostics.HasError() {
		return
	}
	// The second plan of a replacement knows its row by the UID in here.
	resp.Diagnostics.Append(restoreUID(ctx, row.uid, resp.Private)...)
	row.mark, _ = takenOverKey.get(ctx, req.Private)
	moving, _ := movingKey.get(ctx, req.Private)
	if moving {
		meta.plannedIDs.stopped(row.uid)
	}
	if resp.Plan.Raw.IsNull() {
		recorded, _ := leaveObjectKey.get(ctx, req.Private)
		leave, conflict := meta.plannedIDs.drop(row.uid, row.mark, recorded)
		resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, leave)...)
		meta.markOldCount(ctx, row.uid, resp)
		if moving && meta.plannedIDs.givesUp(prior) {
			conflict = movingRowGoes
		}
		addRowConflict(conflict, row, &resp.Diagnostics)
		return
	}
	addRowConflict(meta.plannedIDs.row(prior, row.uid, row.mark, has && next == prior), row, &resp.Diagnostics)
	// If this becomes a replacement, its delete gets this private data.
	meta.markOldCount(ctx, row.uid, resp)
}

// markOldCount marks a planned row whose count of other rows is from the
// refresh of an earlier command, unless this walk met another row as well.
// `terraform destroy` refreshes in one walk and plans the deletes in the next.
func (m *Meta) markOldCount(ctx context.Context, uid string, resp *resource.ModifyPlanResponse) {
	if leave, _ := leaveObjectKey.get(ctx, resp.Private); leave > 0 && !m.plannedIDs.confirmed(uid) && !m.readByThisCommand(ctx, resp.Private) {
		resp.Diagnostics.Append(oldCountKey.set(ctx, resp.Private, true)...)
		return
	}
	resp.Diagnostics.Append(oldCountKey.clear(ctx, resp.Private)...)
}

// heldRow is a row in state, as the plans of one walk compare it.
type heldRow struct {
	plannedID

	uid, mark string
}

// rowUID is the UID a row has in private data, or else in its attributes. A
// webhook subscription has it as its ID.
func rowUID(ctx context.Context, req resource.ModifyPlanRequest, diags *diag.Diagnostics) string {
	if uid := heldUID(ctx, req.Private); uid != "" {
		return uid
	}
	at := "uid"
	if _, has := req.State.Schema.GetAttributes()[at]; !has {
		at = "id"
	}
	var public types.String
	diags.Append(req.State.GetAttribute(ctx, path.Root(at), &public)...)
	return public.ValueString()
}

// expectPlan tells the plans of this walk that Terraform still has to plan a row
// that it has refreshed.
func (m *Meta) expectPlan(ctx context.Context, kind addressedKind, resp *resource.ReadResponse) {
	if m == nil || kind.resourceType == "" || resp.Diagnostics.HasError() || resp.State.Raw.IsNull() || ctx.Value(legacyAnswerKey{}) != nil {
		return
	}
	if id, ok := kind.idIn(ctx, m, resp.State.GetAttribute); ok {
		m.plannedIDs.refreshed(id)
	}
}

// countRefresh counts a row for the plans of this walk before its object is
// read. The function it returns records whether a later row took the object
// over, because that's all the delete of a deposed copy will know.
func (m *Meta) countRefresh(ctx context.Context, public string, req resource.ReadRequest, resp *resource.ReadResponse) func() {
	uid := cmp.Or(heldUID(ctx, req.Private), public)
	if m == nil || uid == "" || ctx.Value(legacyAnswerKey{}) != nil {
		return func() {
			// No refresh was counted, so there is nothing to record.
		}
	}
	mark, _ := takenOverKey.get(ctx, req.Private)
	m.plannedIDs.read(uid, mark)
	return func() {
		resp.Diagnostics.Append(oldCountKey.clear(ctx, resp.Private)...)
		resp.Diagnostics.Append(readByKey.clear(ctx, resp.Private)...)
		if moving, _ := movingKey.get(ctx, req.Private); moving {
			resp.Diagnostics.Append(readByKey.set(ctx, resp.Private, m.command)...)
		}
		if others := m.plannedIDs.others(uid, mark); others > 0 {
			resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, others)...)
			resp.Diagnostics.Append(readByKey.set(ctx, resp.Private, m.command)...)
			return
		}
		resp.Diagnostics.Append(leaveObjectKey.clear(ctx, resp.Private)...)
	}
}

func (m *Meta) readByThisCommand(ctx context.Context, private privateState) bool {
	by, _ := readByKey.get(ctx, private)
	return by != "" && by == m.command
}

func addRowConflict(conflict rowConflict, row heldRow, diags *diag.Diagnostics) {
	switch conflict {
	case sharedID:
		addSharedIDError(row.plannedID, diags)
	case twoRowsStay:
		addTwoRowsError(row, diags)
	case objectGoes:
		warnObjectGoes(row, diags)
	case objectStays:
		warnObjectStays(row, diags)
	case laterRowGoes:
		addLaterRowGoesError(row, diags)
	case movingRowGoes:
		addMovingRowGoesError(row.plannedID, diags)
	case noConflict:
	}
}

func (k addressedKind) plannedIn(ctx context.Context, meta *Meta, plan tfsdk.Plan) (plannedID, bool) {
	if plan.Raw.IsNull() {
		return plannedID{}, false
	}
	return k.idIn(ctx, meta, plan.GetAttribute)
}

func planCreatedID(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, next plannedID, replaced string) {
	shared := meta.plannedIDs.create(next, replaced)
	var configured types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("id"), &configured)...)
	if swapped := meta.plannedIDs.exchange(next); swapped != nil {
		addExchangedIDsError(swapped, &resp.Diagnostics)
		return
	}
	if moving, again := meta.plannedIDs.movesAgain(next, replaced); again {
		addMovingRowGoesError(moving, &resp.Diagnostics)
		return
	}
	if !shared {
		if open := meta.plannedIDs.awaitExchange(ctx); open != nil {
			addTaintedExchangeError(open, &resp.Diagnostics)
			return
		}
	}
	switch {
	case shared && configured.IsNull():
		addSharedTokenError(next, &resp.Diagnostics)
	case shared:
		addSharedIDError(next, &resp.Diagnostics)
	}
}

// addExchangedIDsError refuses a plan whose rows pass their IDs around. Each
// object would lose its old row while the row that takes it over may not have
// started, and the delete can't tell that from a removal.
func addExchangedIDsError(ids []plannedID, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "This plan exchanges the IDs of existing resources",
		redactDiagnosticText(fmt.Sprintf("The `%s` IDs %s move between addresses that this state already holds. Terraform would replace each of them, "+
			"and could delete an object before its new address takes it over. The object would then be lost, although the configuration keeps it. "+
			"This plan was refused.\n\n"+exchangeInStateAdvice, ResourceName(ids[0].kind), exchangedNames(ids))))
}

var exchangeInStateAdvice = "Give each address its earlier `id` and `create_token` again. To exchange the addresses, move the objects in the state instead, " +
	"through an address that nothing uses. For two addresses:\n\n" +
	"    terraform state mv '<address 1>' '<unused address>'\n" +
	"    terraform state mv '<address 2>' '<address 1>'\n" +
	"    terraform state mv '<unused address>' '<address 2>'\n\n" +
	refusedDestroyAdvice

// addTaintedExchangeError refuses a plan that looks like an exchange with one
// tainted row. Terraform plans such a row as if it were a new address, so the
// provider can't tell whether the last ID in the circle is given up or passed on.
func addTaintedExchangeError(ids []plannedID, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "This plan may exchange the IDs of existing resources",
		redactDiagnosticText(fmt.Sprintf("The `%s` IDs %s move between addresses that this state already holds, and one of those rows is tainted. "+
			"Terraform doesn't tell the provider which address a tainted row has. If the addresses exchange their IDs, "+
			"the apply could delete an object that the configuration keeps. This plan was refused.\n\n"+
			"Don't run `terraform untaint` yet. The next plan could then delete or replace these objects.\n\n"+
			exchangeInStateAdvice+"\n\n"+
			"If you added an element to a counted list, put it at the end of the list, so that the others keep their addresses.\n\n"+
			"When each address has its own object again, Terraform still replaces the tainted one. "+
			"To keep that one too, run `terraform untaint '<address>'` for it then, and plan again.", ResourceName(ids[0].kind), exchangedNames(ids))))
}

// exchangedNames names IDs in order. If two are the same, their scopes tell them apart.
func exchangedNames(ids []plannedID) string {
	seen := map[string]int{}
	for _, id := range ids {
		seen[id.id]++
	}
	first, names := ids[0], make([]string, len(ids))
	for i, id := range ids {
		names[i] = fmt.Sprintf("%q", id.id)
		if seen[id.id] == 1 {
			continue
		}
		for _, scope := range []struct {
			name, own string
			differs   bool
		}{
			{"parent", id.parent, slices.ContainsFunc(ids, func(o plannedID) bool { return o.parent != first.parent })},
			{nameProject, id.project, slices.ContainsFunc(ids, func(o plannedID) bool { return o.project != first.project })},
			{nameRegion, id.region, slices.ContainsFunc(ids, func(o plannedID) bool { return o.region != first.region })},
		} {
			if scope.differs {
				names[i] += fmt.Sprintf(" in %s %q", scope.name, scope.own)
			}
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func addSharedIDError(id plannedID, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "Two addresses use the same ID",
		fmt.Sprintf("The `%s` ID %q is already used by another address in this state, or by one this run also creates. "+
			"Both addresses would manage one object, and removing either would delete it. This plan was refused.\n\n"+
			"If one of them already holds this ID in the state, leave that one as it is. Changing or removing it would delete the object. "+
			shellCommands("terraform state show '<address>'")+" prints the ID that an address holds. "+
			"Give the other address its own `id` and `create_token`, or remove it if it's new. "+
			"If you renamed the resource, remove the old block instead, and add a `moved` block from the old address to the new one.\n\n"+refusedDestroyAdvice, ResourceName(id.kind), id.id))
}

func addTwoRowsError(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "Two rows in state hold one object",
		redactDiagnosticText(fmt.Sprintf("Two addresses in this state hold the `%s` %q with the UID %q. "+
			"Replacing or removing either row can delete the object while the other address still holds it. "+
			"Keep one address, and take the other out of the state with `terraform state rm` and out of the configuration. "+
			"This plan was refused.", ResourceName(row.kind), row.id, row.uid)))
}

func addLaterRowGoesError(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "This plan would delete an object that this address keeps",
		redactDiagnosticText(fmt.Sprintf("Two addresses in this state hold the `%s` %q with the UID %q. "+
			"The other address took it over later. This plan deletes that address, usually because the configuration no longer has it. "+
			"That would delete the object for this address too. This plan was refused. "+
			"To keep the object, take the other address out of the state and apply again:\n\n"+
			"    terraform state rm '<address>'\n"+
			"    terraform apply\n\n"+refusedDestroyAdvice, ResourceName(row.kind), row.id, row.uid)))
}

// addMovingRowGoesError refuses a plan that repeats an apply whose delete kept
// its row. Terraform could reach the delete first this time.
func addMovingRowGoesError(id plannedID, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "This plan could delete an object that is moving to another address",
		redactDiagnosticText(fmt.Sprintf("An earlier apply kept the old row of the `%s` %q, because the object hadn't safely reached its new address. "+
			"This plan deletes that row while another address has the same ID, so it could delete the object. This plan was refused.\n\n"+
			keepObjectAdvice+"\n\n`terraform destroy` plans this configuration first, so it's refused too until then.", ResourceName(id.kind), id.id)))
}

// warnObjectGoes warns that the delete of an older row can remove the object
// from a newer one. That happens after a stopped create_before_destroy
// replacement, and when the older of two addresses leaves the configuration.
// Terraform refreshes the old row before the new row's dependencies, so it can
// plan the old row's deletion before discovering the new row.
func warnObjectGoes(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "This plan can delete an object that another row keeps",
		redactDiagnosticText(fmt.Sprintf("Two rows in this state hold the `%s` %q with the UID %q. An earlier apply took the object over for the newer row, "+
			"and didn't drop the older one. The delete of the older row can remove the object, and the apply after that creates a new one. "+
			"To keep the object, don't apply this plan. If it used `-refresh=false`, plan again without that. "+
			"Otherwise run `terraform state rm` for the address that this plan destroys, not for another address that it keeps. "+
			"Then apply with the same `create_token`. If no address holds the object any more, that takes it over again.",
			ResourceName(row.kind), row.id, row.uid)))
}

// warnObjectStays explains a planned delete that sends nothing. Terraform still
// lists it as "will be destroyed", and a user who then takes the wrong address
// out of the state loses the object. This only holds for this plan: the next one
// can read the rows in the other order, and then its delete can remove the object.
func warnObjectStays(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "This plan drops the older of two rows for one object",
		redactDiagnosticText(fmt.Sprintf("Two rows in this state hold the `%s` %q with the UID %q. This plan destroys the older one. "+
			"Applying this plan from a saved file sends no delete, as long as it keeps the newer one. "+
			"Don't run `terraform apply` without the file. It makes its own plan, and the delete in that one can remove the object. "+
			"If you have no file, don't apply. The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps that keep the object.\n\n"+
			"Don't take the newer one out of the state. The older one would then be the only one, and its delete would remove the object.",
			ResourceName(row.kind), row.id, row.uid)))
}

func addSharedTokenError(id plannedID, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root(createTokenAttribute), "Duplicate create token for "+ResourceName(id.kind),
		fmt.Sprintf("Another instance in this configuration or state has the same ID, %q, which comes from this `create_token`. "+
			"Make `create_token` unique per instance. Include `each.key` for `for_each` or `count.index` for `count`. "+
			"If you renamed the resource, use a `moved` block.\n\n"+refusedDestroyAdvice, id.id))
}

func projectScoped(resourceType string) addressedKind {
	return addressedKind{resourceType: resourceType, project: nameProject}
}

func organizationScoped(resourceType string) addressedKind {
	return addressedKind{resourceType: resourceType, project: nameOrganizationID}
}

func nestedUnder(parent, resourceType string) addressedKind {
	return addressedKind{resourceType: resourceType, project: nameProject, parent: parent}
}
