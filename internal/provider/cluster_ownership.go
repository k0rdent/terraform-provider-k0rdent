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

// finishTakeover decides the row of a cluster that an earlier run created. It
// keeps one only for a cluster that's ready, with nothing left to do. Terraform taints a row saved beside an error, and the next apply would
// delete a healthy cluster. Without a row, that apply finds it by its token.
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
