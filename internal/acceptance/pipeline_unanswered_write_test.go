package acceptance

import (
	"net/http"
	"testing"
)

func TestAccPipelineUnansweredWrite(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the recorder intercepts the first cluster write before it reaches the fake")
	for _, tc := range []struct {
		name, method   string
		answer, resent int
	}{
		{"delete-504", http.MethodDelete, http.StatusGatewayTimeout, http.StatusNoContent},
		{"delete-drop", http.MethodDelete, 0, http.StatusNoContent},
		{"patch-503", http.MethodPatch, http.StatusServiceUnavailable, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, tc.name, false)
			defer p.verifyBackend()
			uid := p.create(true)
			p.exerciseUnansweredWrite(uid, tc.method, tc.answer, tc.resent)
			p.requireCreates(1)
		})
	}
}

func (p *pipelineRun) exerciseUnansweredWrite(uid, method string, answer, resent int) {
	p.t.Helper()
	want := []pipelineRequest{
		{method: method, path: p.path, status: answer, fixture: true},
		{method: method, path: p.path, status: resent},
	}
	if method == http.MethodDelete {
		p.adopt()
		p.checkDisplay(uid, p.name)
		p.withUnansweredWrite(want, func() { p.destroy(1, uid) })
		return
	}

	display := p.name + "-renamed"
	p.addEnv("TF_VAR_display_name", display)
	_, plan := p.plan("rename", 0)
	p.requireActions("rename", plan, "update")
	p.withUnansweredWrite(want, func() { p.apply("rename") })
	p.checkDisplay(uid, display)
	p.adopt()
	p.checkState(uid, "active", true)
	p.destroy(1, uid)
}

func (p *pipelineRun) withUnansweredWrite(want []pipelineRequest, apply func()) {
	p.t.Helper()
	start := p.recorder.mark()
	disarm := p.recorder.interceptWrite(want[0].method, want[0].path, want[0].status)
	defer disarm()
	// Keep the ordered evidence even if the saved apply fails before convergence.
	defer p.requireWrites(start, "unanswered write sequence", want...)
	apply()
}
