package acceptance

import "testing"

func TestAccPipeline_DeleteWhileCreating(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "creating", false)
	defer p.verifyBackend()
	if !realAPI {
		p.addEnv("TF_VAR_display_name", neverSettles)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
	p.plan("timeout", 0)
	out := p.applyExpect("timeout", 1)
	mustSay(t, "timed-out create", out, "is still being created", "The cluster isn't active.")
	row := p.observe()
	if row.State != "creating" {
		t.Fatalf("cluster state = %q when the delete flow started, want creating", row.State)
	}
	uid := row.UID
	p.owned[uid] = true
	p.checkState(uid, "creating", true)
	p.requireCreates(1)

	start := p.recorder.mark()
	p.adopt()
	p.checkState(uid, "creating", true)
	if got := p.observe().State; got != "creating" {
		t.Fatalf("cluster state = %q before the destroy plan, want creating", got)
	}
	for _, request := range p.recorder.snapshot()[start:] {
		if request.path == p.path+"/runtime/events" {
			t.Fatalf("adoption polled the create operation: %+v", request)
		}
	}
	p.destroy(1, uid)
	p.requireCreates(1)
}
