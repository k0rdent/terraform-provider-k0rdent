package acceptance

import "testing"

func TestAccPipeline_SkipDestroyWhenNoClusterExists(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "absent", false)
	defer p.verifyBackend()
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	_, plan := p.plan("adopt", 0)
	p.requireActions("adopt", plan)
	if changes := pipelineManagedChanges(plan); len(changes) != 0 {
		t.Fatalf("the absent cluster appeared in the adopt plan: %v", changes)
	}
	p.apply("adopt")
	p.requireNoWrites(start, "absent adoption")
	p.destroy(0, "")
	p.requireGone()
	p.requireCreates(0)
}
