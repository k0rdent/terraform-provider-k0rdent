package provider

import (
	"context"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// provenFailure adds to the record that the create of the row's cluster failed
// for good. The refresh decides it and saves it, because a plan can be made
// twice in one run, and the window could end between the two.
func (c clusterRefresh) provenFailure(ctx context.Context, record createRecord, a clusterAnswer) createRecord {
	now := a.snapshot()
	if record.UID == "" || now.uid != record.UID || !now.endedFailed() || record.matches(now) || !c.failedForGood(a) {
		return record
	}
	if record.Execution == now.execution {
		// The same execution ended a second time, so the cluster came back in
		// between, and it could have been in use.
		if record.failed() {
			return record
		}
	} else if !c.h.readFailed(ctx).inCreate(now.execution) {
		return record
	}
	record.Execution = now.execution
	record.end(now)
	return record
}

// failedForGood reports whether the time is over in which the platform may
// still bring the cluster back. A cancelled operation has no such time.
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
