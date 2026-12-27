package acceptance

import "testing"

func TestAccPipeline_AdoptBeforeDestroy(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "adopt", false)
	defer p.verifyBackend()
	uid := p.create(true)
	out, plan := p.adopt()
	p.requireActions("adopt", plan, "update")
	mustSay(t, "adopt plan", out, "0 to add, 1 to change, 0 to destroy", "adopt_only")
	p.checkState(uid, "active", true)
	p.destroy(1, uid)
	p.requireCreates(1)
}
