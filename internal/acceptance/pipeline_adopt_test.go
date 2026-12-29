package acceptance

import "testing"

// TestAccPipeline_AdoptBeforeDestroy creates a cluster with a token, checks for
// a clean plan, adopts the cluster, and saves a destroy plan. It repeats
// adoption with empty state and destroys the cluster from that state.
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
	uid := p.create()
	_, clean := p.plan("clean", 0, "-detailed-exitcode")
	p.requireActions("the plan after the create", clean)
	out, plan := p.adopt()
	p.requireActions("adopt", plan, "update")
	mustSay(t, "adopt plan", out, "0 to add, 1 to change, 0 to destroy", "adopt_only")
	p.checkState(uid, "active")
	p.planDestroy("destroy-from-the-first-state", uid)

	fresh := p.newDirectory()
	fresh.backend = newPipelineStateBackend(t)
	fresh.backend.attach(fresh.cliRun, "/"+fresh.name)
	defer fresh.verifyBackend()
	fresh.addEnv("TF_VAR_adopt_only", "true")
	fresh.initGuide()
	fresh.adoptIntoEmptyState(uid)
	fresh.destroy(uid)
	fresh.requireCreates(1)
	p.timing.destroy = fresh.timing.destroy
}

// adoptIntoEmptyState adopts the cluster into a state that holds nothing,
// without a write.
func (p *pipelineRun) adoptIntoEmptyState(uid string) {
	p.t.Helper()
	p.adoptStateIntoEmptyState(uid, "active")
}

func (p *pipelineRun) adoptStateIntoEmptyState(uid, lifecycle string) {
	p.t.Helper()
	p.requireNoManagedState()
	start := p.recorder.mark()
	p.planAdoption("fresh-state-adopt", uid)
	p.apply("fresh-state-adopt")
	p.checkState(uid, lifecycle)
	p.requireNoWrites(start, "adoption with the state gone")
}

// The guide has literal platform inputs for the local fake. The release
// suite substitutes the cluster type and pools available on its endpoint.
func newGuidePipeline(t *testing.T, name string) *pipelineRun {
	t.Helper()
	if realAPI {
		return newPipelineRun(t, name)
	}
	p := preparePipelineRun(t, name, &pipelineFastMirror)
	p.initGuideModule()
	return p
}

// initGuide installs the same module newGuidePipeline chose, in a directory
// that newDirectory made.
func (p *pipelineRun) initGuide() {
	p.t.Helper()
	if realAPI {
		p.init()
		return
	}
	p.initGuideModule()
}
