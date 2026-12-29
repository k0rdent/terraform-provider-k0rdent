package provider

import "context"

// bindRefresh records the UID a refresh read, which is all that ties the row to
// its cluster from here on.
func (c clusterRefresh) bindRefresh(ctx context.Context, a clusterAnswer) bool {
	resp := c.resp
	if a.uid == "" || a.cluster.Id != c.h.id {
		resp.Diagnostics.AddError("Cannot confirm the cluster ID and UID", errMissingProof.Error())
		return false
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, a.uid)...)
	resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
	return !resp.Diagnostics.HasError()
}

// finishTakeover evaluates the proposed state for a cluster found during
// create. Returning a row with an error would taint it and could cause
// Terraform to delete a healthy cluster. Without a row, the next apply can
// look up the cluster again.
func finishTakeover(ctx context.Context, v createVerdict, waitErr error) createVerdict {
	if v.project && !v.clear && !v.diagnostics.HasError() {
		return v
	}
	readEnded := v.failedRead || interruptedRun(ctx)
	if v.clear && waitErr == nil && v.diagnostics.HasError() && !readEnded {
		return v // A refusal says what differs, and applying again won't change it.
	}
	stopped := createVerdict{clear: true}
	switch {
	case goingAway(v.state):
		stopped.diagnostics = v.diagnostics.Errors()
	case waitErr != nil:
		addAdvisedError(&stopped.diagnostics, takeoverStoppedSummary(nameCluster), takeoverStoppedDetail, waitErr)
	default:
		stopped.diagnostics = v.diagnostics.Errors()
		stopped.diagnostics.AddError(takeoverStoppedSummary(nameCluster), takeoverStoppedDetail)
	}
	return stopped
}
