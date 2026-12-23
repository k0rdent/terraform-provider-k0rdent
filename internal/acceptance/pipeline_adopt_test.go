package acceptance

import "testing"

func TestAccPipeline_AdoptBeforeDestroy(t *testing.T) {
	t.Parallel()
	var p *pipelineRun
	if realAPI && realOr("ACC_REAL_PIPELINE_TIMING", "") == "1" {
		// Register first so backend verification and cleanup finish before logging.
		t.Cleanup(func() {
			if p != nil {
				if line := p.timing.evidence(!t.Failed() && !t.Skipped()); line != "" {
					t.Log("Saved plan timing", line)
				}
			}
		})
	}
	p = newGuidePipeline(t, "adopt")
	defer p.verifyBackend()
	uid := p.create(true)
	out, plan := p.adopt()
	p.requireActions("adopt", plan, "update")
	mustSay(t, "adopt plan", out, "0 to add, 1 to change, 0 to destroy", "adopt_only")
	p.checkState(uid, "active", true)
	p.destroy(1, uid)
	p.requireCreates(1)
}

// The guide has literal platform inputs for the local fake. The release
// suite substitutes the cluster type and pools available on its endpoint.
func newGuidePipeline(t *testing.T, name string) *pipelineRun {
	t.Helper()
	if realAPI {
		return newPipelineRun(t, name, false)
	}
	p := preparePipelineRun(t, name, &pipelineFastMirror)
	p.initGuideModule()
	return p
}
