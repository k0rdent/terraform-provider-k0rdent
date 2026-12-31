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
		} else {
			meta.noteLateAliasCreator(ctx, kind.resourceType, req.Config)
		}
		planAdoption(ctx, req, resp, meta, kind.resourceType, next, has)
		planAdoptedRowReplaced(ctx, req, resp, meta)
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
		planRowDelete(ctx, req, resp, meta, row, moving)
		return
	}
	addRowConflict(meta.plannedIDs.row(prior, row.uid, row.mark, has && next == prior), row, &resp.Diagnostics)
	if has && next == prior {
		meta.warnAliasDelete(ctx, row, aliasKeeps, &resp.Diagnostics)
	}
	planAdoptedRowStays(ctx, req, resp, meta, row)
	meta.plannedIDs.showsItself(ctx, row.uid, row.mark)
	// If this becomes a replacement, its delete gets this private data.
	meta.markOldCount(ctx, row.uid, resp)
}

// planRowDelete plans the delete of a row. moving is set if an earlier apply kept
// the row because its object was moving to another address.
func planRowDelete(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, row heldRow, moving bool) {
	recorded := meta.recordedOtherRows(ctx, req.Private)
	leave, conflict := meta.plannedIDs.drop(row.uid, row.mark, recorded)
	resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, leave)...)
	meta.markOldCount(ctx, row.uid, resp)
	if moving && meta.plannedIDs.givesUp(row.plannedID) {
		conflict = movingRowGoes
	}
	addRowConflict(conflict, row, &resp.Diagnostics)
	if conflict == noConflict && leave == 0 {
		warnSharedGoes(ctx, req, row, &resp.Diagnostics)
		meta.warnAliasDelete(ctx, row, aliasDrops, &resp.Diagnostics)
	}
	planAdoptedRowGoes(ctx, req, resp, meta, row)
}

// settleRow compares the plan of a row that stays with its state. Defer it first
// in ModifyPlan, so that it runs last: some steps change a plan late, as the
// provider's default tags do.
func settleRow(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if meta == nil || req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	uid := rowUID(ctx, req, &resp.Diagnostics)
	if uid == "" {
		return
	}
	id, conflict := meta.plannedIDs.settle(uid, !resp.Plan.Raw.Equal(req.State.Raw))
	if conflict == twoRowsStay || !resp.Diagnostics.HasError() {
		addRowConflict(conflict, heldRow{plannedID: id, uid: uid}, &resp.Diagnostics)
	}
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
	m.aliasRead(ctx, uid, m.plannedIDs.read(uid, mark))
	return func() {
		resp.Diagnostics.Append(oldCountKey.clear(ctx, resp.Private)...)
		resp.Diagnostics.Append(readByKey.clear(ctx, resp.Private)...)
		if moving, _ := movingKey.get(ctx, req.Private); moving {
			resp.Diagnostics.Append(readByKey.set(ctx, resp.Private, m.command)...)
		}
		if m.plannedIDs.met(uid) > 1 {
			resp.Diagnostics.Append(sharedObjectKey.set(ctx, resp.Private, true)...)
		} else {
			resp.Diagnostics.Append(sharedObjectKey.clear(ctx, resp.Private)...)
		}
		others, currentOnly := m.plannedIDs.others(uid, mark)
		if currentOnly && others > 0 {
			resp.Diagnostics.Append(refreshedCountKey.set(ctx, resp.Private, others)...)
			resp.Diagnostics.Append(readByKey.set(ctx, resp.Private, m.command)...)
			resp.Diagnostics.Append(leaveObjectKey.clear(ctx, resp.Private)...)
			return
		}
		resp.Diagnostics.Append(refreshedCountKey.clear(ctx, resp.Private)...)
		if others > 0 {
			resp.Diagnostics.Append(leaveObjectKey.set(ctx, resp.Private, others)...)
			resp.Diagnostics.Append(readByKey.set(ctx, resp.Private, m.command)...)
			return
		}
		resp.Diagnostics.Append(leaveObjectKey.clear(ctx, resp.Private)...)
	}
}

func (m *Meta) recordedOtherRows(ctx context.Context, private privateState) int {
	leave, _ := leaveObjectKey.get(ctx, private)
	if m.readByThisCommand(ctx, private) {
		count, _ := refreshedCountKey.get(ctx, private)
		return max(leave, count)
	}
	return leave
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
	case twoRowsSame:
		warnTwoRows(row, diags)
	case objectGoes:
		warnObjectGoes(row, diags)
	case objectStays:
		warnObjectStays(row, diags)
	case laterRowGoes:
		addLaterRowGoesError(row, diags)
	case movingRowGoes:
		addMovingRowGoesError(row.plannedID, diags)
	case markedRowGoes:
		warnMarkedRowGoes(row, diags)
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
	if at, beside := meta.plannedIDs.replacesBeside(replaced); beside {
		addTwoRowsError(heldRow{plannedID: at, uid: replaced}, &resp.Diagnostics)
		return
	}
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
		if open := meta.plannedIDs.unrefreshedExchange(); open != nil {
			addUnrefreshedExchangeError(open, &resp.Diagnostics)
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
	exchangeCommands + "\n\n" + refusedDestroyAdvice

var exchangeCommands = shellCommands("    terraform state mv '<address 1>' '<unused address>'\n" +
	"    terraform state mv '<address 2>' '<address 1>'\n" +
	"    terraform state mv '<unused address>' '<address 2>'")

// addTaintedExchangeError refuses a plan that looks like an exchange with one
// row that has no plan. Terraform plans a tainted row as if it were a new
// address, and OpenTofu never plans a row that a `removed` block forgets, so the
// provider can't tell whether the last ID in the circle is given up or passed on.
func addTaintedExchangeError(ids []plannedID, ds *diag.Diagnostics) {
	last, moving := ids[len(ids)-1:], ids[:len(ids)-1]
	ds.AddAttributeError(path.Root("id"), "This plan may exchange the IDs of existing resources",
		redactDiagnosticText(fmt.Sprintf("The `%s` IDs %s move between addresses that this state already holds, and the address with the ID %s is tainted, "+
			"is forgotten by a `removed` block, or has another error in this output. "+
			"The apply could delete an object that the configuration keeps, so this plan was refused.\n\n"+
			"Fix any other error first. If a `removed` block forgets the address, keep the block, run this command for each of these IDs in this order, %s, and plan again:\n\n"+
			shellCommands("    terraform state mv '<address that has the ID now>' '<address that gets it>'")+"\n\n"+
			"`terraform destroy` ignores that block and deletes the object too, unless you first run "+shellCommands("terraform state rm '<address>'", " for it.")+"\n\n"+
			"If the address is tainted, don't untaint it yet. "+exchangeInStateAdvice+"\n\n"+
			"Once each address has its own object again, run "+shellCommands("terraform untaint '<address>'")+" to keep the tainted one too.\n\n"+
			"The section \"Two addresses for one object\" of the guide \"Known limitations\" has more on this.",
			ResourceName(ids[0].kind), exchangedNames(ids), exchangedNames(last), strings.Join(idNames(moving), ", "))))
}

// addUnrefreshedExchangeError refuses a plan with `-refresh=false` that may pass
// IDs round through a tainted row. Without a refresh, the plan can't see that row.
func addUnrefreshedExchangeError(ids []plannedID, ds *diag.Diagnostics) {
	last := ids[len(ids)-1:]
	ds.AddAttributeError(path.Root("id"), "This plan may exchange the IDs of existing resources",
		redactDiagnosticText(fmt.Sprintf("The `%s` IDs %s move between addresses that this state already holds, and %s already exists. "+
			"This plan didn't refresh the state, so it can't tell whether a tainted address in this state has %s. "+
			"The apply could delete an object that the configuration keeps, so this plan was refused. Nothing was sent.\n\n"+
			"Plan again without `-refresh=false`. If an address is tainted, that plan is refused too, and its message has the steps that keep the objects.\n\n"+
			"`terraform destroy -refresh=false` doesn't plan this configuration, so it isn't refused.",
			ResourceName(ids[0].kind), exchangedNames(ids), exchangedNames(last), strings.Join(idNames(last), ", "))))
}

// exchangedNames names IDs alphabetically.
func exchangedNames(ids []plannedID) string {
	names := idNames(ids)
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// idNames keeps the order of the IDs. If two are the same, their scopes tell them apart.
func idNames(ids []plannedID) []string {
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
	return names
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

// twoAddressesHold takes the resource type, the ID and the UID.
const twoAddressesHold = "Two addresses in this state hold the `%s` %q with the UID %q. "

func addTwoRowsError(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "Two addresses in state hold one object",
		redactDiagnosticText(fmt.Sprintf(twoAddressesHold+
			"Replacing or removing either row can delete the object while the other address still holds it. "+
			"This plan was refused.\n\n"+keepOneRowAdvice+"\n\n"+refusedDestroyAdvice, ResourceName(row.kind), row.id, row.uid)))
}

var keepOneRowAdvice = "To keep the object, keep one address. Take the other one out of the state, and then out of the configuration, before you plan again:\n\n" +
	shellCommands("    terraform state rm '<address>'")

// warnTwoRows is for two addresses that this plan leaves alone. Terraform plans
// the configuration like that before a destroy too, and doesn't say which it is.
// An error would block the destroy, and applying this plan sends nothing.
func warnTwoRows(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "Two addresses in state hold one object",
		redactDiagnosticText(fmt.Sprintf(twoAddressesHold+
			"This plan changes neither of them. A plan that changes or replaces one is refused, and removing one from the configuration can delete the object for both.\n\n"+
			keepOneRowAdvice+"\n\n`terraform destroy` deletes the object for both addresses.", ResourceName(row.kind), row.id, row.uid)))
}

func addLaterRowGoesError(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeError(path.Root("id"), "This plan would delete an object that this address keeps",
		redactDiagnosticText(fmt.Sprintf("Two state rows hold the `%s` %q with the UID %q. This plan would delete one row and could remove the object that the other row keeps. "+
			"The provider refused the plan. Check which row the plan would destroy.\n\n"+
			"If the plan destroys a different address, remove only that address from state and apply again:\n\n"+
			shellCommands("    terraform state rm '<address>'\n"+
				"    terraform apply")+"\n\n"+
			"If the plan destroys a deposed object, it is an old copy of the same address after a stopped replacement. `terraform state rm` removes both copies. "+
			"Verify the live UID and find the import ID in the resource's Import section. Then back up the state and import the live object at the same address:\n\n"+
			shellCommands("    terraform state pull > takeover.tfstate\n"+
				"    terraform state rm '<address>'\n"+
				"    terraform import '<address>' '<import-id>'\n"+
				"    terraform plan")+"\n\n"+refusedDestroyAdvice, ResourceName(row.kind), row.id, row.uid)))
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
// plan the old row's deletion before discovering the new row. The new row then
// plans an update, which protects the object from the delete of a deposed copy
// (see showsItself). Another address looks the same here, but its delete can
// come first.
func warnObjectGoes(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "This plan can delete an object that another address keeps",
		redactDiagnosticText(fmt.Sprintf(twoAddressesHold+"An earlier apply gave it to the newer one and stopped before it dropped the older one.\n\n"+
			"If this plan destroys a deposed object, which is the old copy of a stopped replacement, and updates the same address in place, apply it. The object stays. "+
			"But first check that the plan replaces nothing else. "+
			"It can replace a resource that takes a value from a data source with `depends_on` on this address, or that has this whole address in `replace_triggered_by`. Name the `id` of this address there instead.\n\n"+
			"If this plan destroys another address, or doesn't update the one it keeps, it can delete the object, so don't apply it. "+
			"If it used `-refresh=false`, plan again without that. "+
			"If refresh was enabled, run `terraform state rm` for the address that this plan destroys and leave the other address in state. Then plan again. "+
			"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the details.",
			ResourceName(row.kind), row.id, row.uid)))
}

func warnMarkedRowGoes(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "This plan can delete an object with two takeover marks",
		redactDiagnosticText(fmt.Sprintf(twoAddressesHold+"Both state entries record earlier takeovers. Their timestamps may come from clocks that disagree. The provider hadn't counted the entry that stays when Terraform planned the deletion.\n\n"+
			"If this plan destroys a different address, applying it will delete the object for both addresses. To keep it, take only the address this plan destroys out of state with "+shellCommands("terraform state rm '<address>'")+", then plan again. "+
			"If this plan destroys a deposed copy of this same address after a stopped replacement, leave the state alone and apply again.",
			ResourceName(row.kind), row.id, row.uid)))
}

// warnSharedGoes warns about the delete of a row whose refresh met another row for
// the object. `terraform destroy` with `-target` can delete it and keep the other
// one. Terraform doesn't show the warnings of the refresh before a destroy, and a
// refusal here would also block a full destroy.
func warnSharedGoes(ctx context.Context, req resource.ModifyPlanRequest, row heldRow, ds *diag.Diagnostics) {
	if shared, _ := sharedObjectKey.get(ctx, req.Private); !shared {
		return
	}
	ds.AddAttributeWarning(path.Root("id"), "This plan deletes an object that two addresses hold",
		redactDiagnosticText(fmt.Sprintf("When Terraform last refreshed this state, two addresses held the `%s` %q with the UID %q. "+
			"This plan deletes the object, also if it keeps the other address, as `-target` can. "+
			"To keep the object, don't apply this plan. Take the address that this plan destroys out of the state, and then out of the configuration:\n\n"+
			shellCommands("    terraform state rm '<address>'")+"\n\n"+
			"If this plan destroys both addresses, this warning needs no action.",
			ResourceName(row.kind), row.id, row.uid)))
}

// warnObjectStays explains a planned delete that sends nothing. Terraform still
// lists it as "will be destroyed", and a user who then takes the wrong address
// out of the state loses the object. This only holds for this plan: the next one
// can read the rows in the other order, and then its delete can remove the object.
func warnObjectStays(row heldRow, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), "This plan drops the older of two addresses for one object",
		redactDiagnosticText(fmt.Sprintf(twoAddressesHold+"This plan destroys the older one. "+
			"If that's a deposed object, which is the old copy of a stopped replacement, apply as usual. The object stays.\n\n"+
			"If it's another address, only apply this plan from a saved file. `terraform apply` without the file makes a new plan, which can delete the object. "+
			"Don't take the newer address out of the state. "+
			"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps that keep the object.",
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
