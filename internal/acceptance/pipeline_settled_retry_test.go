package acceptance

import "testing"

func TestAccPipeline_RetryAfterCreationSettles(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "retry-settled", false)
	defer p.verifyBackend()
	uid := p.timedOutCreate()
	pipelineRequireSettledRetry(t, p, uid)
	pipelineFinishRetry(t, p, uid)
}
