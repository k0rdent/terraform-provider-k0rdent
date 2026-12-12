package acceptance

import (
	"net/http"
	"testing"
)

const pipelineForeignUID = "00000000-0000-4000-8000-000000000123"

func pipelineIdentityRefresh(t *testing.T) {
	p := newPipelineRun(t, "identity-refresh", false)
	defer p.verifyBackend()
	uid := p.keepPipelineIdentity()
	out := p.planIdentityRetry(uid, func(row map[string]any) int {
		delete(row, "uid")
		return readyClusterRead(row)
	})
	mustSay(t, "refresh identity warning", out, "didn't confirm which cluster answered")
	p.editReads(readyClusterRead)
	start := p.recorder.mark()
	p.apply("identity-retry")
	p.requireNoWrites(start, "confirmed resume")
	p.checkState(uid, "active", true)
	p.finishFailedIdentity(uid)
}

func pipelineIdentityApply(t *testing.T) {
	p := newPipelineRun(t, "identity-apply", false)
	defer p.verifyBackend()
	uid := p.keepPipelineIdentity()
	start := p.recorder.mark()
	p.planIdentityRetry(uid, omitClusterField("uid"))
	p.refuseForeignIdentity(uid, start)
	p.finishFailedIdentity(uid)
}

func pipelineIdentityDrift(t *testing.T) {
	p := newPipelineRun(t, "identity-drift", false)
	defer p.verifyBackend()
	uid := p.keepPipelineIdentity()
	start := p.recorder.mark()
	p.planIdentityRetry(uid, func(row map[string]any) int {
		row["displayName"] = "out-of-band-change"
		return http.StatusOK
	})
	p.refuseForeignIdentity(uid, start)
	p.editReads(readyClusterRead)
	p.addEnv("TF_VAR_display_name", p.name)
	start = p.recorder.mark()
	p.plan("identity-reconciled", 0)
	p.requireNoWrites(start, "metadata reconciliation plan")
	p.apply("identity-reconciled")
	p.requireWrites(start, "confirmed metadata reconciliation", pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK})
	p.checkDisplay(uid, p.name)
	p.finishFailedIdentity(uid)
}

func (p *pipelineRun) keepPipelineIdentity() string {
	p.t.Helper()
	p.addEnv("TF_VAR_display_name", neverSettles)
	uid := p.keepUnconfirmedCreate("identity-initial", forbidNthRead(1, ""))
	p.checkState(uid, "creating", true)
	return uid
}

func (p *pipelineRun) planIdentityRetry(uid string, edit func(map[string]any) int) string {
	p.t.Helper()
	p.editReads(edit)
	out, plan := p.plan("identity-retry", 0)
	p.requireActions("unconfirmed identity resume", plan, "update")
	p.failedKeyedChange(plan)
	p.checkState(uid, "creating", true)
	return out
}

func (p *pipelineRun) refuseForeignIdentity(uid string, start int) {
	p.t.Helper()
	p.editReads(func(row map[string]any) int {
		row["uid"] = pipelineForeignUID
		return readyClusterRead(row)
	})
	p.refuseSavedResume("identity-retry", start)
	p.checkState(uid, "creating", true)
}

func readyClusterRead(row map[string]any) int {
	row["state"] = "active"
	return http.StatusOK
}
