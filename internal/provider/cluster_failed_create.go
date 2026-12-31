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
// close between plans.
func (c clusterRefresh) provenFailure(ctx context.Context, record createRecord, a clusterAnswer) createRecord {
	now := a.snapshot()
	if record.UID == "" || now.uid != record.UID || !now.endedFailed() || record.matches(now) || !c.failedForGood(a) {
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
