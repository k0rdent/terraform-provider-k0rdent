package acceptance

import (
	"net/http"
	"slices"
	"testing"
)

// A readback naming another UID is the identity error even under keep. With
// the pipeline's create token no row is recorded, and the next plan's apply
// claims the same cluster by that token.
func pipelineFailedOtherUID(t *testing.T) {
	pipelineFailedReadback(t, "readback-other", true, func(row map[string]any) { row["uid"] = pipelineForeignUID })
}

// A readback with no UID can't name another cluster, so the create is kept
// with a warning, its row unsettled.
func pipelineFailedMissingUID(t *testing.T) {
	pipelineFailedReadback(t, "readback-missing", false, func(row map[string]any) { delete(row, "uid") })
}

func pipelineFailedReadback(t *testing.T, id string, another bool, changeUID func(map[string]any)) {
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
	if another {
		p.requireRejectedReadback(out)
	} else {
		p.requireFailedStateRejected(uid)
		p.requireFailedReadbackWarning(out)
	}
	p.checkFailedApply("readback-identity", out, code, 1)
	_, plan := p.plan("readback-identity-again", 0)
	p.failedKeyedChange(plan)
	if slices.Contains(pipelineActions(plan), "delete+create") {
		t.Fatal("the same-configuration plan after a readback refusal replaced the cluster")
	}
	if another {
		p.finishClaimedIdentity(uid)
		return
	}
	p.finishFailedIdentity(uid)
}

// finishClaimedIdentity applies the plan that follows a rejected readback:
// with no row, it claims the same cluster by the create token, sending no
// create. Then the cluster is destroyed.
func (p *pipelineRun) finishClaimedIdentity(uid string) {
	p.t.Helper()
	p.editReads(nil)
	p.apply("readback-identity-again")
	p.checkHeldUID(uid, true)
	p.destroy(1, uid)
	p.require404()
	p.requireCreates(1)
}

func (p *pipelineRun) requireFailedStateRejected(uid string) {
	p.t.Helper()
	if p.checkHeldUID(uid, true).attributes.State == "failed" {
		p.t.Error("rejected readback recorded failed state for the held UID")
	}
}

// requireRejectedReadback requires the identity error, no row in state, and
// no failure recorded for the cluster. Terraform still evaluates the
// postcondition on the cleared row, which adds its own "Invalid index".
func (p *pipelineRun) requireRejectedReadback(out string) {
	p.t.Helper()
	errs := pipelineErrors.FindAllString(out, -1)
	if len(errs) == 0 || errs[0] != "Error: Could not confirm the cluster's identity" ||
		slices.ContainsFunc(errs[1:], func(e string) bool { return e != "Error: Invalid index" }) {
		p.t.Errorf("rejected readback didn't fail on the identity error alone:\n%s", out)
	}
	mustSay(p.t, "rejected readback", out, pipelineForeignUID, "state records no cluster")
	mustNotSay(p.t, "rejected readback", out, "Warning: Could not confirm the cluster after create", "The platform failed the cluster create")
	if rows := p.state(); len(rows) != 0 {
		p.t.Fatalf("rejected readback left %d state rows, want none", len(rows))
	}
}

func (p *pipelineRun) requireFailedReadbackWarning(out string) {
	p.t.Helper()
	p.requireOnlyActivePostcondition("failed readback identity guard", out)
	mustSay(p.t, "failed readback identity guard", out, "Warning: Could not confirm the cluster after create", "Could not confirm the cluster's identity")
	mustNotSay(p.t, "failed readback identity guard", out, "The platform failed the cluster create")
}
