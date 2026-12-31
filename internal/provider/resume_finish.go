package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func (p resumable[M]) resume(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	return onlyResume(req.Plan.Raw, req.State.Raw) && p.finish(ctx, req, resp)
}

func (p resumable[M]) finish(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	was := priorState(ctx, req.State)
	failed := p.waitsOutFailed != nil && p.waitsOutFailed(ctx, was, req.Private)
	marked := createUnsettled(ctx, req.Private)
	if marked && was == stateDeleting {
		refuseCreateTeardown(&resp.Diagnostics)
		return true
	}
	if !p.needsResume(was, failed, marked) {
		return false
	}
	ctx, cancel := withTimeout(ctx, p.timeout, p.fallback, &resp.Diagnostics)
	defer cancel()
	last := ""
	defer func() {
		if resp.Diagnostics.HasError() && p.errorState != nil {
			resp.Diagnostics.Append(p.errorState(ctx, &resp.State, last)...)
		}
	}()
	if resp.Diagnostics.HasError() {
		return true
	}
	if !failed && !marked {
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
	}
	if !p.waitForCreate(ctx, resp, failed, &last) {
		return true
	}
	got, ok := p.readConfirmed(ctx, resp, failed, &last)
	if !ok {
		return true
	}
	if changed := p.saveConfirmed(ctx, req, resp, got); changed != "" {
		p.errorState = nil // Don't restore the pre-wait state over the confirmed read.
		reportResumeDrift(&resp.Diagnostics, changed)
	}
	return true
}

func (p resumable[M]) needsResume(was string, failed, marked bool) bool {
	return was == creatingState || failed || marked || p.resumeUnknown && was == ""
}

func reportResumeDrift(diags *diag.Diagnostics, changed string) {
	diags.AddError("The planned "+changed+" changed while waiting",
		"The platform returned a different or missing "+changed+". State contains the confirmed result. Plan again before applying dependent changes.")
}

// A changed attribute requires a new plan with the confirmed state, bypassing
// the fallback that restores the prior state on a failed wait.
func (p resumable[M]) saveConfirmed(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, got M) string {
	if p.afterRead != nil {
		resp.Diagnostics.Append(p.afterRead(ctx, &got)...)
		if resp.Diagnostics.HasError() {
			return ""
		}
	}
	if p.observationOnly {
		resp.Diagnostics.Append(resp.State.Set(ctx, &got)...)
		if !resp.Diagnostics.HasError() {
			resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		}
		return ""
	}
	return p.recordFinished(ctx, req, resp, got)
}

func (p resumable[M]) waitForCreate(ctx context.Context, resp *resource.UpdateResponse, failed bool, last *string) bool {
	err := p.wait(createPollContext(ctx))
	if p.identityError != nil && p.identityError(ctx, err, &resp.Diagnostics) {
		return false
	}
	if err != nil {
		*last = stoppedCreateState(err)
		if !failed {
			recordStoppedCreate(ctx, err, &resp.State, resp.Private, &resp.Diagnostics)
		}
	}
	switch {
	case err != nil && p.reportWait != nil && p.reportWait(err):
		return false
	case *last == stateDeleting || *last == deletedState:
		p.reportFinalRead(ctx, resp, *last, err)
		return false
	case err != nil:
		p.reportStopped(ctx, err, failed, &resp.Diagnostics)
		return false
	}
	return true
}

func (p resumable[M]) readConfirmed(ctx context.Context, resp *resource.UpdateResponse, failed bool, last *string) (M, bool) {
	got, ok := p.readCurrent(ctx, resp)
	if !ok {
		return got, false
	}
	for p.classify != nil {
		state, pending, err := p.classify(ctx, got)
		*last = state
		if err != nil {
			p.reportFinalRead(ctx, resp, state, err)
			return got, false
		}
		if !pending {
			return got, true
		}
		if !p.waitForCreate(ctx, resp, failed, last) {
			return got, false
		}
		got, ok = p.readCurrent(ctx, resp)
		if !ok {
			return got, false
		}
	}
	return got, true
}

func (p resumable[M]) readCurrent(ctx context.Context, resp *resource.UpdateResponse) (M, bool) {
	return readSettled(func() (M, bool, diag.Diagnostics) { return p.read(ctx) },
		fmt.Sprintf("The %s disappeared while its create finished", p.kind),
		fmt.Sprintf("The %s settled, and reading it back answered 404.", p.kind), &resp.Diagnostics)
}

func (p resumable[M]) reportFinalRead(ctx context.Context, resp *resource.UpdateResponse, state string, err error) {
	if state == failedState {
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
	if goingAway(state) {
		resp.Diagnostics.AddError(fmt.Sprintf("The %s's unfinished create is being torn down", p.kind),
			fmt.Sprintf("The final create read reports %q. Don't send another delete. Plan again after the object answers 404. The error: %s", state, err))
		return
	}
	p.reportStopped(ctx, err, state == failedState, &resp.Diagnostics)
}
