package acceptance

import "testing"

func TestAccPipeline_RetryAfterCreationSettles(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "retry-settled")
	defer p.verifyBackend()
	uid := p.timedOutCreate()
	pipelineRequireSettledRetry(t, p, uid)
	pipelineFinishRetry(t, p, uid)
}

func pipelineRequireSettledRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	settled := p.wait("active")
	if settled.UID != uid {
		t.Fatalf("settled create changed the platform UID from %s to %s", uid, settled.UID)
	}
	start := p.recorder.mark()
	out, plan := p.plan("retry", 0)
	p.requireActions("settled retry", plan)
	mustSay(t, "settled retry", out, "No changes.")
	p.apply("retry")
	p.requireNoWrites(start, "settled retry")
}
