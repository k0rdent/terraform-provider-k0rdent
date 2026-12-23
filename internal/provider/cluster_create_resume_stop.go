package provider

import (
	"context"
)

func (u *clusterUpdate) stopOnChangedSettlement(ctx context.Context, editContext func() context.Context, resumed resumable[clusterModel]) bool {
	checkCtx := ctx
	if resumed.observationOnly || u.state.State.ValueString() == settledState {
		checkCtx = editContext()
	}
	if u.resp.Diagnostics.HasError() || !u.confirm(checkCtx) {
		return true
	}
	switch u.state.State.ValueString() {
	case settledState:
		if !u.admitChange(checkCtx, u.req.Private) {
			return true
		}
		if resumed.observationOnly {
			return false
		}
		// A wait authorizes no edits. The confirmation already saw an
		// active cluster, so record that answer without polling again.
		if changed := resumed.saveConfirmed(ctx, *u.req, u.resp, u.observed); changed != "" {
			reportResumeDrift(&u.resp.Diagnostics, changed)
		}
		return true
	case failedState:
		if waitsOnFailed(u.plan.OnFailed, u.state.failed) {
			// Use the normal failure window and execution check. A confirmation
			// alone cannot establish a terminal create failure.
			resumed.finish(ctx, *u.req, u.resp)
		}
	case stateDeleting, deletedState:
		u.resp.Diagnostics.Append(tearingDownCluster(u.state.State.ValueString()).diagnostics...)
	case "":
		if resumed.observationOnly {
			u.resp.Diagnostics.AddError("Could not confirm cluster readiness", "The cluster returned no lifecycle state. Nothing was written. Plan again before applying the edit.")
		}
	default:
		u.refuseUnsettledChange(ctx, false)
	}
	return true
}

func (u *clusterUpdate) stopAfterRecovery(ctx context.Context, editContext func() context.Context, resumed *resumable[clusterModel], classified bool) bool {
	resp := u.resp
	if resp.Diagnostics.HasError() || !resumed.observationOnly {
		return true
	}
	if classified {
		resumed.waitsOutFailed = nil
	}
	retained := u.observed.State.ValueString() == failedState && !waitsOnFailed(u.plan.OnFailed, u.observed.failed)
	u.recordObserved(ctx)
	editCtx := editContext()
	if resp.Diagnostics.HasError() || !u.confirm(editCtx) || !u.admitChange(editCtx, u.req.Private) {
		return true
	}
	if classified {
		if u.state.State.ValueString() == creatingState {
			// The operation restarted. Wait again without authorizing a write.
			return resumed.finish(ctx, *u.req, resp)
		}
		if !u.record.matches(u.confirmation) {
			u.record.forgetFailure()
			resp.Diagnostics.AddError("The cluster failure changed during recovery", "The confirmation no longer matches the failed create. Nothing was written. Plan again.")
			return true
		}
	}
	if retained && u.canKeepFailedSettings() {
		return false
	}
	if !classified && u.finishPendingFailedCreate(ctx, resumed) {
		return true
	}
	return u.refuseUnsettledChange(ctx, classified)
}

func (u *clusterUpdate) canKeepFailedSettings() bool {
	return u.state.State.ValueString() == failedState && !waitsOnFailed(u.plan.OnFailed, u.state.failed) &&
		onlyProviderSettingsChanged(u.plan, u.state)
}

func (u *clusterUpdate) finishPendingFailedCreate(ctx context.Context, resumed *resumable[clusterModel]) bool {
	return u.state.State.ValueString() == failedState && u.record.pending() && resumed.finish(ctx, *u.req, u.resp)
}

func (u *clusterUpdate) refuseUnsettledChange(ctx context.Context, classified bool) bool {
	resp := u.resp
	state := u.state.State.ValueString()
	if state == stateDeleting || state == deletedState {
		resp.Diagnostics.Append(tearingDownCluster(state).diagnostics...)
		return true
	}
	if state == settledState || state == failedState && classified {
		return false
	}
	_, metadata, _ := u.plan.metadata().patch(ctx, u.state.metadata())
	if metadata || !onlyProviderSettingsChanged(u.plan, u.state) || u.retag {
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.AddError("The cluster changed after recovery", "The cluster no longer reads active. Plan again before changing it.")
		return true
	}
	return false
}
