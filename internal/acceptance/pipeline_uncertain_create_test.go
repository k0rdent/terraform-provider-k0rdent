package acceptance

import (
	"net/http"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func pipelineResumeMissingUID(t *testing.T) {
	p := newPipelineRun(t, "resume-uid", false)
	defer p.verifyBackend()
	p.addEnv("TF_VAR_display_name", neverSettles)
	uid := p.keepUnconfirmedCreate("uncertain", forbidNthRead(1, ""))
	p.checkState(uid, "creating", true)
	p.planUncertainResume()
	p.editReads(omitClusterField("uid"))
	p.refuseSavedResume("resume", p.recorder.mark())
	p.checkState(uid, "creating", true)
	p.finishFailedIdentity(uid)
}

func pipelineResumeMissingState(t *testing.T) {
	p := newPipelineRun(t, "resume-state", false)
	defer p.verifyBackend()
	p.addEnv("TF_VAR_display_name", "readback")
	uid := p.keepUnconfirmedCreate("uncertain", forbidNthRead(2, "active"))
	p.checkHeldUID(uid, true)
	p.editReads(omitClusterField("state"))
	p.planUncertainResume()
	p.refuseSavedResume("resume", p.recorder.mark())
	p.checkHeldUID(uid, true)
	p.editReads(nil)
	p.plan("ready", 0)
	p.apply("ready")
	p.checkState(uid, "active", true)
	p.finishFailedIdentity(uid)
}

func (p *pipelineRun) keepUnconfirmedCreate(label string, edit func(map[string]any) int) string {
	p.t.Helper()
	p.editReads(edit)
	p.plan(label, 0)
	out := p.applyExpect(label, 1)
	mustSay(p.t, "unconfirmed kept create", out, "Warning: Could not confirm the cluster after create")
	p.requireOnlyActivePostcondition("unconfirmed kept create", out)
	p.editReads(nil)
	uid := p.observe().UID
	p.owned[uid] = true
	return uid
}

func (p *pipelineRun) planUncertainResume() {
	p.t.Helper()
	_, plan := p.plan("resume", 0)
	p.requireActions("uncertain resume", plan, "update")
	change := p.failedKeyedChange(plan)
	unknown, ok := change.Change.AfterUnknown.(map[string]any)
	if !ok || unknown["state"] != true {
		p.t.Fatalf("uncertain resume after_unknown = %v, want unknown state", change.Change.AfterUnknown)
	}
}

func (p *pipelineRun) failedKeyedChange(plan *tfjson.Plan) *tfjson.ResourceChange {
	p.t.Helper()
	rows := pipelineManagedChanges(plan)
	if len(rows) != 1 || rows[0].Address != p.keyedAddress() {
		p.t.Fatalf("saved plan doesn't have exactly one managed change for %s", p.keyedAddress())
	}
	return rows[0]
}

func (p *pipelineRun) refuseSavedResume(label string, start int) {
	p.t.Helper()
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", label+".tfplan")
	mustSay(p.t, "saved resume refusal", out, "Nothing was written", "Plan again")
	p.requireNoWrites(start, "saved resume refusal")
	p.checkFailedApply(label, out, code, 1)
}

func (p *pipelineRun) finishFailedIdentity(uid string) {
	p.t.Helper()
	p.editReads(nil)
	p.adoptWithoutRuntimeReads()
	p.checkHeldUID(uid, true)
	p.destroy(1, uid)
	p.require404()
	p.requireCreates(1)
}

func forbidNthRead(n int, state string) func(map[string]any) int {
	return func(row map[string]any) int {
		if state == "" || row["state"] == state {
			n--
			if n == 0 {
				return http.StatusForbidden
			}
		}
		return http.StatusOK
	}
}

func omitClusterField(field string) func(map[string]any) int {
	return func(row map[string]any) int {
		delete(row, field)
		return http.StatusOK
	}
}
