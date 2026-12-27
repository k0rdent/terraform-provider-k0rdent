package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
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
	diags := recording.diags
	var none M
	var priorReceipt string
	lookup := create.lookup
	create.lookup = func(ctx context.Context, id string) createLookup {
		l := lookup(ctx, id)
		if l.found {
			priorReceipt = l.receipt
		}
		return l
	}
	outcome, made, createDiags := create.run(ctx)
	diags.Append(createDiags...)
	if outcome == createFailed {
		return none, false
	}
	if made.claimed && create.key.durableToken && f.claim != nil {
		return f.transfer(ctx, create, made, priorReceipt, recording)
	}
	return f.finish(ctx, create, outcome, made, recording)
}

func (f createFinish[M]) finish(ctx context.Context, create convergingCreate, outcome createOutcome, made createdAs, recording createRecording) (M, bool) {
	plan, state, private, diags := recording.plan, recording.state, recording.private, recording.diags
	var none M
	id := made.id
	diags.Append(recordUnconfirmed(ctx, plan, state, id)...)
	if f.parentAttr != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(f.parentAttr), f.parentID)...)
	}
	setCreatedScope(ctx, f.target, state, diags)
	diags.Append(recordUID(ctx, private, made.uid)...)
	create.key.reservation.record(ctx, private, diags)
	if f.adoptReceipt != nil {
		recordOwnershipReceipt(ctx, private, create.key.ownershipReceipt(), diags)
	}
	if outcome == createUnconfirmed {
		return none, false
	}

	receipt := ""
	if f.adoptReceipt != nil {
		receipt = create.key.ownershipReceipt()
	}
	pinCreate(ctx, private, made.uid, create.key.token, receipt, diags)
	if made.uid != "" {
		ctx = watchPin(ctx, &objectPin{target: f.target, id: id, uid: made.uid, proof: proofFor(create.key.token, receipt)})
	}
	return f.afterWait(ctx, create, made, f.wait(ctx, id), recording)
}

// afterWait decides the row from how the create's wait ended, and from the
// last answer that proved the object.
func (f createFinish[M]) afterWait(ctx context.Context, create convergingCreate, made createdAs, waitErr error, recording createRecording) (M, bool) {
	state, private, diags := recording.state, recording.private, recording.diags
	var none M
	id := made.id
	projected, shown, held := f.heldAnswer(ctx, made.uid)
	waitErr = shown.carriedInto(waitErr)
	if !create.key.identifies(made.uid) && stillRunning(waitErr) && !failedWhenStopped(waitErr) {
		state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
		addAdvisedError(diags, "Could not confirm the "+create.kind+" create", "No state row was recorded. Check whether the create landed before retrying. "+createRecoveryAdvice(create.kind, create.resourceName, create.importID(id), create.key.durableToken && !create.requireImport), waitErr)
		return none, false
	}
	stop := createStop{kind: create.kind, resourceName: create.resourceName, uid: made.uid, keep: f.keepOnTimeout}
	got, ok, read := f.readAfterWait(ctx, create, id, waitErr, stop)
	if !ok && waitErr == nil && read.cut(ctx, made.uid) {
		f.keepInterruptedReadback(ctx, create, projected, held, recording)
		return got, false
	}
	if !ok {
		if create.key.identifies(made.uid) {
			read.diags = read.keepAdvice(create, waitErr)
		}
		diags.Append(read.diags...)
		if waitErr == nil {
			f.reportReceived(create, read, diags)
		}
		if held && stop.kept(waitErr) {
			f.recordHeld(ctx, projected, recording)
		}
		f.recordStopped(ctx, create, waitErr, stop, recording)
		return got, false
	}
	diags.Append(read.diags...)
	bound, ok := f.confirmIdentity(ctx, create, made, got, recording)
	if !ok {
		return bound, false
	}
	return bound, f.readyAfterCreate(ctx, create, bound, private, diags)
}

// recordStopped records the row a create's stopped wait leaves.
func (f createFinish[M]) recordStopped(ctx context.Context, create convergingCreate, waitErr error, stop createStop, recording createRecording) {
	state, diags := recording.state, recording.diags
	if waitErr != nil {
		recordStoppedCreate(ctx, waitErr, state, recording.private, diags)
	}
	if stop.kept(waitErr) && stoppedCreateState(waitErr) == "" {
		// A kept create that stopped before its first read is still creating.
		diags.Append(state.SetAttribute(ctx, path.Root(nameState), types.StringValue(creatingState))...)
	}
	if !create.key.identifies(stop.uid) {
		// No read proved what a 504 named, and a configured id may name an object this
		// state never managed: a row without a UID would bind to whatever a refresh finds.
		state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
	}
}

func (f createFinish[M]) heldAnswer(ctx context.Context, uid string) (M, answerFailure, bool) {
	if f.held == nil {
		var none M
		return none, answerFailure{}, false
	}
	return f.held(ctx, uid)
}

func (f createFinish[M]) readyAfterCreate(ctx context.Context, create convergingCreate, bound M, private privateWriter, diags *diag.Diagnostics) bool {
	// Only the projected read can establish readiness, including grants
	// and the far side of a peering. A prior successful poll can be stale.
	current := bound.scoped().settlement
	switch {
	case current.outcome == settled:
		return true
	case f.reportSettlement(create, current, diags):
	default:
		diags.Append(unsettledCreateKey.set(ctx, private, true)...)
		diags.AddError(newObjectUnconfirmed+create.kind+" is ready",
			"The final read did not confirm readiness. Terraform marks the retained row tainted. "+untaintAdvice(create.kind, create.resourceName))
	}
	return false
}

func matchesClaimedCreate(key createKey, made createdAs, id, uid, remoteToken string) bool {
	return key.durableToken && id == made.id && uid == made.uid && key.sdkKey().Owns(sdk.CreateIdentity{ID: id, UID: uid, Token: remoteToken})
}

func (f createFinish[M]) confirmIdentity(ctx context.Context, create convergingCreate, made createdAs, got M, recording createRecording) (M, bool) {
	state, private, diags := recording.state, recording.private, recording.diags
	var none M
	id := made.id
	if made.uid == "" {
		proven, keep := create.proveAfterWait(ctx, id, diags)
		if proven == "" {
			if !keep {
				state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
			}
			return none, false
		}
		made.uid = proven
		diags.Append(recordUID(ctx, private, made.uid)...)
	}
	if receipt := create.key.ownershipReceipt(); f.ownership != nil && receipt != "" {
		token, live := f.ownership(got)
		if live != receipt || !matchesClaimedCreate(create.key, made, got.scoped().id, got.scoped().uid, token) {
			state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
			diags.AddError(newObjectUnconfirmed+create.kind+"'s receipt", "No new state row was recorded. Check the live ID, UID, create token and receipt before retrying.")
			return none, false
		}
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
	create.key.reservation.confirm(uid, diags)
	return got, !diags.HasError()
}
