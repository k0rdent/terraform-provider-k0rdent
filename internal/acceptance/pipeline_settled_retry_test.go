package acceptance

import "testing"

func TestAccPipeline_RetryAfterCreationSettles(t *testing.T) {
	t.Parallel()
	p, uid := pipelineTimedOutCreate(t, "retry-settled")
	defer p.verifyBackend()
	pipelineRequireSettledRetry(t, p, uid)
	pipelineFinishRetry(t, p, uid)
}
