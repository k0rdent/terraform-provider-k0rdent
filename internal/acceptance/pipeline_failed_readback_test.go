package acceptance

import (
	"net/http"
	"slices"
	"testing"
)

func pipelineFailedOtherUID(t *testing.T) {
	pipelineFailedReadback(t, "readback-other", func(row map[string]any) { row["uid"] = pipelineForeignUID })
}

func pipelineFailedMissingUID(t *testing.T) {
	pipelineFailedReadback(t, "readback-missing", func(row map[string]any) { delete(row, "uid") })
}

func pipelineFailedReadback(t *testing.T, id string, changeUID func(map[string]any)) {
	t.Helper()
	p := newPipelineRun(t, id, false)
	defer p.verifyBackend()
	p.plan("readback-identity", 0)
	activeReads, injected := 0, 0
	p.editReads(func(row map[string]any) int {
		if row["state"] == "active" {
			activeReads++
			if activeReads > 1 {
				injected++
				row["state"], row["stateReason"], row["stateMessage"] = "failed", "RESERVATION_FAILED", "fixture failure"
				changeUID(row)
			}
		}
		return http.StatusOK
	})
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", "readback-identity.tfplan")
	p.editReads(nil)
	if injected == 0 {
		t.Fatal("failed readback fixture never fired after the first active read")
	}
	t.Logf("failed readback fixture: %d of %d active reads", injected, activeReads)
	uid := p.observe().UID
	p.owned[uid] = true
	p.requireFailedStateRejected(uid)
	p.requireFailedReadbackWarning(out)
	p.checkFailedApply("readback-identity", out, code, 1)
	_, plan := p.plan("readback-identity-again", 0)
	p.failedKeyedChange(plan)
	if slices.Contains(pipelineActions(plan), "delete+create") {
		t.Fatal("the same-configuration plan after a readback refusal replaced the cluster")
	}
	p.finishFailedIdentity(uid)
}

func (p *pipelineRun) requireFailedStateRejected(uid string) {
	p.t.Helper()
	if p.checkHeldUID(uid, true).attributes.State == "failed" {
		p.t.Error("rejected readback recorded failed state for the held UID")
	}
}

func (p *pipelineRun) requireFailedReadbackWarning(out string) {
	p.t.Helper()
	p.requireOnlyActivePostcondition("failed readback identity guard", out)
	mustSay(p.t, "failed readback identity guard", out, "Warning: Could not confirm the cluster after create", "Could not confirm the cluster's identity")
	mustNotSay(p.t, "failed readback identity guard", out, "The platform failed the cluster create")
}
