package provider

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// take begins the takeover of uid for a new row, and marks that row. It reports
// false while this process deletes the object for another row. The create ends
// it with endTakeover.
func (t *takeovers) take(ctx context.Context, uid string, private privateWriter, diags *diag.Diagnostics) bool {
	taken, _ := t.reserve(ctx, uid, time.Time{}, nil, private, diags)
	return taken
}

// reserve distinguishes a local delete from a refusal by the shared alias
// store. Only a local delete returns a reservation to wait for.
func (t *takeovers) reserve(ctx context.Context, uid string, lookedAt time.Time, checked *reservedDeletes, private privateWriter, diags *diag.Diagnostics) (taken bool, deleting *reservedDeletes) {
	if t == nil || uid == "" {
		return true, nil
	}
	mark := time.Now().UTC().Format(takeoverTimeLayout) + "-" + rand.Text()
	if deleting := t.begin(uid, mark, lookedAt, checked); deleting != nil {
		return false, deleting
	}
	alias := aliasApplyFor(ctx, uid)
	if alias.root != nil && !alias.begin(ctx, mark) {
		t.end(mark, false, nil)
		return false, nil
	}
	diags.Append(takenOverKey.set(ctx, private, mark)...)
	return true, nil
}

// endTakeover is the last step of a create. From here on the row it saved has
// the object, or the object is free again.
func (m *Meta) endTakeover(ctx context.Context, resp *resource.CreateResponse) {
	if m == nil || m.takeovers == nil {
		return
	}
	if mark, _ := takenOverKey.get(ctx, resp.Private); mark != "" {
		saved := !resp.State.Raw.IsNull()
		uid := m.takeovers.end(mark, saved, m.failedCreates)
		if alias := aliasApplyFor(ctx, uid); alias.root != nil {
			alias.finish(ctx, mark, saved)
		}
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
func (m *Meta) startDelete(ctx context.Context, kind string, held deleteIdentity, req resource.DeleteRequest, resp *resource.DeleteResponse) (context.Context, func(), bool) {
	mark, _ := takenOverKey.get(ctx, req.Private)
	leave, _ := leaveObjectKey.get(ctx, req.Private)
	old, _ := oldCountKey.get(ctx, req.Private)
	wait, cancel := m.Wait.takeoverWait(ctx)
	defer cancel()
	object := deletedObject{uid: held.uid, at: held.at, deposed: m.plannedIDs.replanned(held.uid, mark)}
	if removed, _ := movingRemovedKey.get(ctx, req.Private); removed && leave == 0 && m.takeovers.unclaimed(object, mark, m.failedCreates) {
		if m.webhookTakeoverKept(ctx, held.uid, mark) {
			m.reportDeleteFate(ctx, kind, held, leave, object.deposed, leavesObject, resp)
			return ctx, noDeleteCleanup, false
		}
		resp.Diagnostics.Append(movingKey.set(ctx, resp.Private, true)...)
		addMovingRemovedError(kind, held.id, &resp.Diagnostics)
		return ctx, noDeleteCleanup, false
	}
	done, fate := m.takeovers.startDelete(object, mark, m.failedCreates)
	for fate == beingTaken && m.takeovers.await(wait, object) {
		done, fate = m.takeovers.startDelete(object, mark, m.failedCreates)
	}
	if fate == goesOut {
		fate = m.plannedIDs.deletes(held.uid, deposedRowCount(ctx, req.Private, object.deposed, leave), old)
	}
	if fate == goesOut {
		row := aliasDeleteRow{kind: kind, held: held, leave: leave, deposed: object.deposed}
		ctx = watchDeleteAnswers(ctx, "", m.Wait.outage())
		cleanup, ours := m.startAliasDelete(wait, ctx, row, mark, req.Private, done, resp)
		return ctx, cleanup, ours
	}
	done(fate)
	m.reportDeleteFate(ctx, kind, held, leave, object.deposed, fate, resp)
	return ctx, noDeleteCleanup, false
}

type aliasDeleteRow struct {
	kind    string
	held    deleteIdentity
	leave   int
	deposed bool
}

func (m *Meta) startAliasDelete(ctx, operation context.Context, row aliasDeleteRow, mark string, private privateState, done func(deleteFate), resp *resource.DeleteResponse) (func(), bool) {
	alias := aliasApplyFor(ctx, row.held.uid)
	release, fate, err := alias.deletion(ctx, mark)
	if fate == goesOut {
		finish := func() {
			release()
			done(reservedDeleteOutcome(operation, resp))
		}
		stopped, _ := aliasMoveStoppedKey.get(ctx, private)
		if stopped {
			failed, _ := aliasClaimFailedKey.get(ctx, private)
			// A full destroy removes every address. A confirmed failed
			// takeover saved no peer row in the interrupted command.
			if !failed || row.deposed || !parentRunsFullDestroy() {
				return m.finishStoppedAliasDelete(ctx, row, failed, release, finish, done, resp)
			}
		}
		return finish, true
	}
	done(fate)
	interrupted := ctx.Err()
	ctx = context.WithoutCancel(ctx)
	if fate == beingTaken || fate == takeoverFailed {
		resp.Diagnostics.Append(aliasMoveStoppedKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.Append(aliasMoveIDKey.set(ctx, resp.Private, rand.Text())...)
		resp.Diagnostics.Append(aliasClaimFailedKey.set(ctx, resp.Private, fate == takeoverFailed)...)
	}
	if err != nil && (fate != beingTaken || !errors.Is(err, interrupted)) {
		resp.Diagnostics.AddError("Could not check for a takeover by another provider alias",
			"Nothing was deleted, and the row stays in state. Check that Terraform and its provider processes can write to the runner's temporary directory. Then plan and apply again.")
		return noDeleteCleanup, false
	}
	m.reportDeleteFate(ctx, row.kind, row.held, row.leave, row.deposed, fate, resp)
	return noDeleteCleanup, false
}

func reservedDeleteOutcome(ctx context.Context, resp *resource.DeleteResponse) deleteFate {
	if !resp.Diagnostics.HasError() {
		return goesOut
	}
	if ctx.Err() == nil && deleteLeftObject(ctx) {
		return leavesObject
	}
	return deleteUnfinished
}

func (m *Meta) finishStoppedAliasDelete(ctx context.Context, row aliasDeleteRow, failed bool, release, finish func(), done func(deleteFate), resp *resource.DeleteResponse) (func(), bool) {
	if row.deposed {
		switch deposedAliasMoveFate(ctx, row.held.uid, failed) {
		case goesOut:
			return finish, true
		case leavesObject:
			release()
			done(leavesObject)
			m.reportDeleteFate(ctx, row.kind, row.held, row.leave, row.deposed, leavesObject, resp)
			return noDeleteCleanup, false
		}
		resp.Diagnostics.AddError("A move across provider aliases stopped",
			"Nothing was deleted, and the old copy stays in state. To finish replacing it, run terraform apply with refresh and without a saved plan or a target. "+
				"Use the regular CLI with a private temporary directory that both provider processes can write. "+
				"If another address still has the old object, keep its resource block in the configuration for that apply. "+
				"If the old copy still stays, add a resource block for the old object under another provider alias. Run "+shellCommands("terraform import '<new address>' '<import ID>'")+" using the resource's documented import ID, then run terraform apply. "+
				"The imported address keeps the object while Terraform removes the old copy.")
	} else {
		addAliasMoveStoppedError(row.kind, row.held.id, &resp.Diagnostics)
	}
	release()
	done(cannotTell)
	return noDeleteCleanup, false
}

// Core plans a deposed delete again during apply and uses the old copy's
// private data. That copy can't clear its stopped move with an update.
func deposedAliasMoveFate(ctx context.Context, uid string, failed bool) deleteFate {
	meta, hasMeta := ctx.Value(aliasApplyKey{}).(*Meta)
	kind, hasKind := ctx.Value(aliasResourceKindKey{}).(string)
	if !hasMeta || !hasKind || meta == nil || meta.command == "" || kind == "" {
		return cannotTell
	}
	root, dir := meta.aliasObject(uid, kind)
	if root == nil {
		return cannotTell
	}
	facts, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return cannotTell
	}
	return deposedAliasReadFate(root, dir, facts, failed)
}

func deposedAliasReadFate(root *os.Root, dir string, facts []fs.DirEntry, failed bool) deleteFate {
	// A target or a saved plan can hide a row. If the takeover was still
	// running when the delete stopped, require a kept row to retire the copy.
	canDelete := failed && countAliasReads(facts) == 1
	self := strconv.Itoa(os.Getpid())
	for _, fact := range facts {
		name := fact.Name()
		if aliasKeepsFromPeer(root, dir, name, self, "", "") {
			return leavesObject
		}
		if strings.HasPrefix(name, string(aliasReadAgain)+"-") {
			canDelete = false
		}
	}
	if canDelete {
		return goesOut
	}
	return cannotTell
}
func addAliasMoveStoppedError(kind, id string, ds *diag.Diagnostics) {
	ds.AddError("A move across provider aliases stopped", redactDiagnosticText(fmt.Sprintf(
		"An earlier apply stopped while moving the %s %q to another address. Nothing was deleted, and the row stays in state. "+
			"If the new address has the object, run "+shellCommands("terraform state rm '<old address>'")+", then run `terraform apply` to keep the object or `terraform destroy` to delete it. "+
			"If only the old address has it, use a `moved` block and run `terraform apply` to finish the move. To delete it instead, restore the old resource block, run `terraform apply`, then run `terraform destroy`.", kind, id)))
}

func (m *Meta) reportDeleteFate(ctx context.Context, kind string, held deleteIdentity, leave int, deposed bool, fate deleteFate, resp *resource.DeleteResponse) {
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
		if held.deposedAdvice != "" && deposed {
			resp.Diagnostics.Append(movingDeposedKey.set(ctx, resp.Private, true)...)
			advice = held.deposedAdvice
		} else if m.takeovers.createPlanRefused(held.uid, m.failedCreates) {
			advice = "To keep the object, restore the old address's configuration and remove the new address. " +
				"To delete the object, make the same edits and run `terraform destroy`."
		}
		addBeingTakenError(kind, held.id, advice, fate == takeoverFailed, &resp.Diagnostics)
	default:
		resp.Diagnostics.AddWarning("The replacement adopted the same object", redactDiagnosticText(fmt.Sprintf(
			"This run's replacement, or another address, now holds the %s %q. The provider dropped this copy from state and sent no delete. "+
				"To replace the object, use a new `create_token`, and a new `id` if you set one.", kind, held.id)))
	}
}

// deposedRowCount preserves the marked rows counted by the saved plan's refresh.
// Terraform replans a deposed delete from refreshed state in a new command, so
// its plan no longer counts those rows. Ordinary deletes still need fresh evidence.
func deposedRowCount(ctx context.Context, private privateState, deposed bool, leave int) int {
	if deposed {
		count, _ := refreshedCountKey.get(ctx, private)
		return max(leave, count)
	}
	return leave
}

// takeoverWait bounds the wait of a kind whose delete has no timeout.
func (c waitConfig) takeoverWait(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, bounded := ctx.Deadline(); bounded {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, cmp.Or(c.Timeout, DefaultOperationTimeout))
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
