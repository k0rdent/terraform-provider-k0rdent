package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func newCreateFinish[M scopedModel](target clusterTarget, plan M, what string,
	wait func(context.Context, clusterTarget, string, string) error,
	read func(context.Context, clusterTarget, string, M) (M, bool, diag.Diagnostics)) createFinish[M] {
	return createFinish[M]{
		target: target,
		wait:   func(ctx context.Context, id string) error { return wait(ctx, target, id, what) },
		read:   func(ctx context.Context, id string) (M, bool, diag.Diagnostics) { return read(ctx, target, id, plan) },
	}
}

func nestedCreateFinish[M scopedModel](target clusterTarget, plan M, attr, parent string,
	wait func(context.Context, clusterTarget, string, string) error,
	read func(context.Context, clusterTarget, string, string, M) (M, bool, diag.Diagnostics)) createFinish[M] {
	return createFinish[M]{
		target: target, parentAttr: attr, parentID: parent,
		wait: func(ctx context.Context, id string) error { return wait(ctx, target, parent, id) },
		read: func(ctx context.Context, id string) (M, bool, diag.Diagnostics) {
			return read(ctx, target, parent, id, plan)
		},
	}
}

func (f createFinish[M]) run(ctx context.Context, create convergingCreate, recording createRecording) (M, bool) {
	var none M
	outcome, made, diags := create.runReserved(ctx, recording, func(createdAs) bool { return f.claimed != nil }, nil)
	recording.diags.Append(diags...)
	if outcome == createFailed || made.rejectsUID(create.kind, made.uid, recording.diags) {
		return none, false
	}
	if made.claimed && f.claimed != nil {
		if made.uid == "" {
			return f.takeOverNamed(ctx, create, made, recording)
		}
		if !made.keptAtStop(ctx, f.keepOnTimeout, f.matchesAtStop(made)) {
			return f.takeOver(ctx, create, made, recording)
		}
	}
	return f.finish(ctx, create, made, recording)
}

// runReserved settles a takeover reservation before the caller uses its UID.
// Only a lookup before any create request can start over after a local delete.
func (c convergingCreate) runReserved(ctx context.Context, recording createRecording, claim func(createdAs) bool, reset func()) (createOutcome, createdAs, diag.Diagnostics) {
	var checked *reservedDeletes
	var excluded *map[string]struct{}
	outcome, made, diags := c.run(ctx)
	for outcome == createDone && made.claimed && made.uid != "" && claim(made) {
		taken, deleting := recording.reserveTakeover(ctx, c.kind, made, checked, &diags)
		if taken {
			made.reserved = true
			break
		}
		checked = deleting
		switch c.awaitLocalDelete(ctx, made.lookedAt, deleting) {
		case leavesObject:
			resumeSearch(ctx)
		case goesOut:
			if excluded == nil {
				excluded = new(make(map[string]struct{}))
			}
			(*excluded)[deleting.uid] = struct{}{}
			if reset != nil {
				reset()
			}
			resumeSearch(ctx)
			outcome, made, diags = c.run(ctx)
		default:
			addDeletedElsewhere(c.kind, made.id, &diags)
			return createFailed, createdAs{}, diags
		}
	}
	made.excludedUIDs = excluded
	return outcome, made, diags
}

func (r createRecording) reserveTakeover(ctx context.Context, kind string, made createdAs, checked *reservedDeletes, diags *diag.Diagnostics) (bool, *reservedDeletes) {
	// A project takeover uses the create's context even after a recovery read.
	if kind != nameProject {
		var release func()
		ctx, release = createReservationContext(ctx)
		defer release()
	}
	return r.taken.reserve(ctx, made.uid, made.lookedAt, checked, r.private, diags)
}

// awaitLocalDelete releases the search before waiting. The delete already
// holds its reservation and the create holds neither a search nor a claim.
func (c convergingCreate) awaitLocalDelete(ctx context.Context, lookedAt time.Time, deleting *reservedDeletes) deleteFate {
	if lookedAt.IsZero() || deleting == nil {
		return deleteUnfinished
	}
	ctx, cancel := c.retryWait.takeoverWait(ctx)
	defer cancel()
	takesNothing(ctx)
	select {
	case <-ctx.Done():
	case <-deleting.ended:
		if ctx.Err() == nil {
			return deleting.fate
		}
	}
	return deleteUnfinished
}

func (f createFinish[M]) finish(ctx context.Context, create convergingCreate, made createdAs, recording createRecording) (M, bool) {
	plan, state, private, diags := recording.plan, recording.state, recording.private, recording.diags
	if !made.claimed && recording.submittedPlan != nil {
		plan = *recording.submittedPlan
	}
	id := made.id
	diags.Append(recordUnconfirmed(ctx, plan, state, id)...)
	if f.parentAttr != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(f.parentAttr), f.parentID)...)
	}
	setCreatedScope(ctx, f.target, state, diags)
	diags.Append(recordUID(ctx, private, made.uid)...)
	if made.uid != "" {
		ctx = watchPin(ctx, &objectPin{target: f.target, id: id, uid: made.uid})
	}
	return f.afterWait(ctx, create, made, f.wait(createPollContext(ctx), id), recording)
}

// afterWait decides the row from how the create's wait ended, and from the
// last answer that proved the object.
func (f createFinish[M]) afterWait(ctx context.Context, create convergingCreate, made createdAs, waitErr error, recording createRecording) (M, bool) {
	state, private, diags := recording.state, recording.private, recording.diags
	var none M
	id := made.id
	projected, shown, held := f.heldAnswer(ctx, made.uid)
	waitErr = shown.carriedInto(waitErr)
	if made.uid == "" && stillRunning(waitErr) && !failedWhenStopped(waitErr) {
		state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
		create.addUnseen(diags, waitErr)
		return none, false
	}
	stop := createStop{kind: create.kind, resourceName: create.resourceName, uid: made.uid, keep: f.keepOnTimeout}
	got, ok, read := f.readAfterWait(ctx, create, id, waitErr, stop)
	if !ok && waitErr == nil && read.cut(ctx, made.uid) {
		f.keepInterruptedReadback(ctx, create, projected, held, recording)
		return got, false
	}
	if !ok {
		if made.uid != "" {
			read.diags = read.keepAdvice(create, waitErr)
		}
		diags.Append(read.diags...)
		if waitErr == nil {
			f.reportReceived(create, read, diags)
		}
		if held && stop.kept(waitErr) {
			f.recordHeld(ctx, projected, recording)
		}
		f.recordStopped(ctx, waitErr, stop, recording)
		return got, false
	}
	diags.Append(read.diags...)
	bound, ok := f.confirmIdentity(ctx, create, made, got, recording)
	if !ok {
		return bound, false
	}
	sawActive := held && projected.scoped().settlement.name == settledState
	return bound, f.readyAfterCreate(ctx, create, bound, sawActive, private, diags)
}

func (f createFinish[M]) recordStopped(ctx context.Context, waitErr error, stop createStop, recording createRecording) {
	state, diags := recording.state, recording.diags
	if waitErr != nil {
		recordStoppedCreate(ctx, waitErr, state, recording.private, diags)
	}
	if stop.kept(waitErr) && stoppedCreateState(waitErr) == "" {
		// A kept create that stopped before its first read is still creating.
		diags.Append(state.SetAttribute(ctx, path.Root(nameState), types.StringValue(creatingState))...)
	}
	if stop.uid == "" {
		// No read proved what a 504 named, and a configured id may name an object this
		// state never managed: a row without a UID would bind to whatever a refresh finds.
		state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
	}
}

func (f createFinish[M]) readyAfterCreate(ctx context.Context, create convergingCreate, bound M, sawActive bool, private privateWriter, diags *diag.Diagnostics) bool {
	// Only the projected read can establish readiness, including grants
	// and the far side of a peering. A prior successful poll can be stale.
	current := bound.scoped().settlement
	switch {
	case current.outcome == settled:
		return true
	case f.keepUpdatingReadback && sawActive && current.name == updatingState:
		diags.Append(updatingReadbackWarning(create.kind))
		// The create stays unfinished, so the next plan waits for the same object.
		diags.Append(unsettledCreateKey.set(ctx, private, true)...)
		return true
	case f.reportSettlement(create, current, diags):
	default:
		diags.Append(unsettledCreateKey.set(ctx, private, true)...)
		diags.AddError(newObjectUnconfirmed+create.kind+" is ready",
			"The final read did not confirm readiness. Terraform marks the retained row tainted. "+untaintAdvice(create.kind, create.resourceName))
	}
	return false
}

func (f createFinish[M]) confirmIdentity(ctx context.Context, create convergingCreate, made createdAs, got M, recording createRecording) (M, bool) {
	state, private, diags := recording.state, recording.private, recording.diags
	var none M
	id := made.id
	if made.uid == "" {
		made.uid = create.proveAfterWait(ctx, id, diags)
		if made.uid == "" || made.rejectsUID(create.kind, made.uid, diags) {
			state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
			return none, false
		}
		diags.Append(recordUID(ctx, private, made.uid)...)
	}
	return bindReadback(ctx, create, made, got, recording)
}

// bindReadback records what the wait read back only when its UID is the one
// the create proved. A 504 that named the ID left no proven UID, so the ID is
// read again first, and only an object that read proves is this create's counts.
func bindReadback[M scopedModel](ctx context.Context, create convergingCreate, made createdAs, got M, recording createRecording) (M, bool) {
	state, private, diags := recording.state, recording.private, recording.diags
	var none M
	id := made.id
	uid := got.scoped().uid
	if made.uid == "" || uid == "" {
		diags.AddError(fmt.Sprintf("Could not confirm the new %s's identity", create.kind),
			fmt.Sprintf("Reading %q after its create didn't show both the UID the create proved and the UID read back, so the provider can't tell it's the object this apply made. Nothing from the read was recorded. Run `terraform plan` to refresh state before applying again.", id))
		return none, false
	}
	if made.uid != uid {
		diags.AddError(fmt.Sprintf("The new %s changed identity during create", create.kind),
			fmt.Sprintf("Reading %q found another object under that ID. Terraform kept the created object's UID in state. Run `terraform plan` to refresh state before applying again.", id))
		return none, false
	}
	saveCreatedState(ctx, got, state, private, diags)
	return got, !diags.HasError()
}
