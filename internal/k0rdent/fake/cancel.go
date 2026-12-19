package fake

import (
	"fmt"
	"net/http"
)

const neverSettles = "fake-never-settles"

const cancelLoses = "fake-cancel-loses"

const scaleCancelUnconfirmed = "fake-scale-cancel-unconfirmed"

const scaleCancelledUnchanged = "Scale cancelled, nothing changed."

func (s *state) cancelCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	var body struct {
		ExecutionID string `json:"executionId"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ExecutionID == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "executionId is required")
		return
	}
	running := ""
	if c.op != nil {
		running = c.op.executionID
	}
	if status := c.cancelReplayStatus(running, body.ExecutionID); status != 0 {
		writeJSON(w, status, s.clusterBody(region, c, false))
		return
	}
	if (c.state == "creating" || c.state == "updating") && running != body.ExecutionID {
		errorEnvelope(w, http.StatusConflict, "", fmt.Sprintf(
			"cluster %q is running operation %q, not %q; re-read the cluster and cancel its current operation",
			c.id, running, body.ExecutionID), []any{map[string]any{"reason": "CONFLICT_VERSION"}})
		return
	}
	if c.state != "creating" && c.state != "updating" {
		apiError(w, http.StatusConflict, "CONFLICT", fmt.Sprintf(
			"cluster %q is %s; cancel requires an operation in flight (creating or updating)", c.id, c.state))
		return
	}

	c.op.status = "cancelling"
	c.reads = 0
	writeJSON(w, http.StatusAccepted, s.clusterBody(region, c, false))
}

func (c *cluster) cancelReplayStatus(running, requested string) int {
	if (c.state == "failed" || c.state == "active") && c.op != nil && c.op.status == "cancelled" && running == requested {
		return http.StatusOK
	}
	if c.op != nil && c.op.status == "cancelling" && running == requested {
		return http.StatusAccepted
	}
	return 0
}

func (c *cluster) settleCancel(o *objects) (bool, error) {
	if c.op == nil || c.op.status != "cancelling" {
		return false, nil
	}
	c.reads++
	if c.reads < settleAfter {
		return true, nil
	}
	c.reads = 0
	if nameCarries(c.displayName, cancelLoses) && c.metadataTargets != nil {
		return true, c.commitPoolMetadata(o)
	}
	if nameCarries(c.displayName, cancelLoses) {
		return true, c.complete(o)
	}
	if c.targets != nil && c.upgradeTo == nil && !nameCarries(c.displayName, scaleCancelUnconfirmed) {
		c.targets = nil
		c.state, c.stateReason, c.stateMessage = "active", "", scaleCancelledUnchanged
		err := c.finish("cancelled")
		c.op.reason = "CANCELLED"
		return true, err
	}
	if c.metadataTargets != nil {
		return true, c.undoPoolMetadata("cancelled", "", "the node pool change was cancelled; the pools keep their current labels and taints")
	}
	c.targets, c.upgradeTo = nil, nil
	c.state = "failed"
	c.stateReason = "CANCELLED"
	c.stateMessage = "the in-flight operation was cancelled"
	return true, c.finish("cancelled")
}
