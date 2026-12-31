package provider

import (
	"context"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// provenFailure records a confirmed create failure once the recovery window
// closes or the platform reports cancellation. Refresh makes this decision
// because Terraform can plan twice in one run and the window may
// close between plans. A cluster that was once active finished its create, so
// no later answer makes the provider replace it on its own.
func (c clusterRefresh) provenFailure(ctx context.Context, record createRecord, a clusterAnswer) createRecord {
	now := a.snapshot()
	if record.UID == "" || now.uid != record.UID {
		return record
	}
	marked := markedBuilt(ctx, c.req.Private, now.uid)
	if marked || c.prior.State.ValueString() == settledState {
		return c.onceBuilt(ctx, record, now, marked)
	}
	if !now.endedFailed() || record.matches(now) || !c.failedForGood(a) {
		return record
	}
	if record.Execution == now.execution {
		// The platform's watchdog can fail a stalled create, and record its end
		// again when the run really ends. A cluster that became active only
		// fails again under another execution.
		if record.failed() && (now.cancelled() != record.Cancelled || !now.completed.After(record.CompletedAt)) {
			return record
		}
	} else if !c.h.readFailed(ctx).inCreate(now.execution) {
		return record
	}
	record.Execution = now.execution
	record.end(now)
	return record
}

// onceBuilt is the record of a cluster that was active before. Once it leaves
// that state, the record goes and the mark for a built cluster stays.
func (c clusterRefresh) onceBuilt(ctx context.Context, record createRecord, now clusterNow, marked bool) createRecord {
	if now.state == k0rdent.ClusterStateActive {
		return record
	}
	record.forget()
	if !marked && c.resp.Private != nil {
		c.resp.Diagnostics.Append(builtClusterKey.set(ctx, c.resp.Private, now.uid)...)
	}
	return record
}

// failedForGood reports whether the recovery window has closed. Cancelled
// operations have no recovery window.
func (c clusterRefresh) failedForGood(a clusterAnswer) bool {
	if cluster.IsFinalFailure(k0rdent.StateReason(a.snapshot().reason)) {
		return true
	}
	var failure behavior.ProvisionalFailure
	return failure.Age(true, behavior.LocalFailureTime(a.cluster.FailedAt(), a.response)) >= c.window()
}

func (c clusterRefresh) window() time.Duration {
	return c.r.meta.Wait.ProvisionalFailureWindow
}
