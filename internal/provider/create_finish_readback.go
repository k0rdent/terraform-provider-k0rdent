package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// waitReadback is what the read after a create's wait said: its
// diagnostics, whether it found the object gone, and what it received
// before any error. found reports that the object's own read answered, with
// got projected from that answer. refused reports an answer the create's pin
// refused as another object, and unpinned a read with no pin to check it.
// answered reports a complete refusal of a read the readback reports.
type waitReadback[M scopedModel] struct {
	diags    diag.Diagnostics
	gone     bool
	got      M
	found    bool
	refused  bool
	unpinned bool
	answered bool
}

// cut reports a final read that the run's interrupt cut short with nothing
// adverse received: no answer showing a failure, a teardown or another
// identity, and no complete error answer. Either the object's read got no
// answer, or it answered as the create's object with uid, neither failed nor
// going away, and a read after it was cut. Anything else the read received
// decides the create.
func (r waitReadback[M]) cut(ctx context.Context, uid string) bool {
	if !interruptedRun(ctx) || uid == "" || r.rulesOutCut() {
		return false
	}
	if !r.found {
		return true
	}
	got := r.got.scoped()
	return got.uid == uid && !adverseSettlement(got.settlement)
}

// rulesOutCut reports a read the create can't treat as cut: it found the
// object gone, the create's pin refused its answer, it had no pin to check
// that answer, or it received a complete error answer.
func (r waitReadback[M]) rulesOutCut() bool {
	return r.gone || r.refused || r.unpinned || r.answered
}

// keepAdvice returns the errors of a create whose row is kept, with the way to
// keep its object when a token or a read failed and nothing showed the object
// gone, replaced, failed or going away.
func (r waitReadback[M]) keepAdvice(create convergingCreate, waitErr error) diag.Diagnostics {
	diags := taintedWithoutToken(r.diags, create.kind, create.resourceName)
	adverse := r.gone || r.refused || r.found && adverseSettlement(r.got.scoped().settlement)
	if failedReadOf(waitErr) || waitErr == nil && !adverse {
		return taintedAfterFailedRead(diags, create.kind, create.resourceName)
	}
	return diags
}

// adverseSettlement reports a settlement that shows the object failing or
// going away.
func adverseSettlement(s createSettlement) bool {
	return s.name == failedState || goingAway(s.name) || s.outcome == failsProvisionally || s.outcome == failsTerminally
}

// reportReceived reports the failure or teardown the final read received,
// when an error after it, such as an interrupt, kept it from finishing.
func (f createFinish[M]) reportReceived(create convergingCreate, read waitReadback[M], diags *diag.Diagnostics) {
	if !read.found || !adverseSettlement(read.got.scoped().settlement) {
		return
	}
	f.reportSettlement(create, read.got.scoped().settlement, diags)
}

func (f createFinish[M]) readAfterWait(ctx context.Context, create convergingCreate, id string, waitErr error, stop createStop) (M, bool, waitReadback[M]) {
	var read waitReadback[M]
	pin := watchedPin(ctx)
	read.unpinned = pin == nil
	var refusals int32
	if pin != nil {
		refusals = pin.refusals.Load()
	}
	got, ok := finishCreateWait(waitErr, stop, f.waitFailure(create, &read.diags), createWaitReadback[M]{
		read: func() (M, bool, diag.Diagnostics) {
			final := behavior.WithFinalAnswers(ctx)
			m, found, ds := f.read(final, id)
			read.got, read.found = m, found
			read.gone = !found && !ds.HasError()
			read.refused = pin != nil && pin.refusals.Load() != refusals
			read.answered = behavior.FinalRefusalReceived(final)
			return m, found, ds
		},
		goneSummary: fmt.Sprintf("The new %s could not be read back", create.kind),
		goneDetail:  fmt.Sprintf("`%s` reported %q as created but reading it answered 404.", create.operation, id),
	}, &read.diags)
	return got, ok, read
}

// keepInterruptedReadback keeps the row of a create whose wait the platform
// answered `active`, when the run is interrupted during the final read and
// that read received nothing adverse (waitReadback.cut). Its errors then come
// only from the interrupt, so they're dropped. The row stays unsettled with no `state`, recording what the active answer
// showed, and the next plan waits for the same object.
func (f createFinish[M]) keepInterruptedReadback(ctx context.Context, create convergingCreate, projected M, held bool, recording createRecording) {
	state, private, diags := recording.state, recording.private, recording.diags
	if held {
		f.recordHeld(ctx, projected, recording)
	}
	diags.Append(state.SetAttribute(ctx, path.Root(nameState), types.StringNull())...)
	diags.Append(unsettledCreateKey.set(ctx, private, true)...)
	diags.Append(keptReadbackWarning(create.kind, "If the next refresh reads it `active`, the plan is empty. "))
}

// recordHeld records, for a create kept when its wait stopped, what a refresh
// projects from the last answer that proved the object, without another
// request. Otherwise the first refresh-only plan after the apply reports
// those fields as changed. recordStopped then sets the row's lifecycle.
func (f createFinish[M]) recordHeld(ctx context.Context, projected M, recording createRecording) {
	state, diags := recording.state, recording.diags
	diags.Append(state.Set(ctx, &projected)...)
	if f.parentAttr != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(f.parentAttr), f.parentID)...)
	}
	setCreatedScope(ctx, f.target, state, diags)
}

const newObjectUnconfirmed = "Could not confirm the new "

// reportSettlement reports a final read's teardown or failure, and whether
// it showed one.
func (f createFinish[M]) reportSettlement(create convergingCreate, current createSettlement, diags *diag.Diagnostics) bool {
	switch {
	case goingAway(current.name):
		addTeardownError(diags, create.kind, current.name)
	case current.failure != nil && current.name == failedState:
		f.waitFailure(create, diags)(current.failure)
	default:
		return false
	}
	return true
}

func (f createFinish[M]) waitFailure(create convergingCreate, diags *diag.Diagnostics) func(error) {
	return func(err error) {
		var mismatch pinUIDError
		if errors.As(err, &mismatch) {
			diags.AddError(newObjectUnconfirmed+create.kind, mismatch.Error())
			return
		}
		summary := f.waitSummary
		if summary == "" {
			summary = fmt.Sprintf("The %s did not become active", create.kind)
		}
		switch {
		case stoppedCreateState(err) == stateDeleting || stoppedCreateState(err) == deletedState:
			addTeardownError(diags, create.kind, stoppedCreateState(err))
		case f.reportWait != nil:
			f.reportWait(diags, summary, err)
		case failedWhenStopped(err):
			addAdvisedError(diags, summary, "Nothing was deleted. "+
				replaceAdvice(create.kind, create.resourceName), err)
		default:
			addWaitError(diags, summary, err)
		}
	}
}
