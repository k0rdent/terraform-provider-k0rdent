package acceptance

import (
	"os"
	"strings"
	"testing"
)

func TestAccPipeline_DeleteWhileCreating(t *testing.T) { //nolint:paralleltest // the kind pause scales a shared worker, so this test must run alone
	kindRealAPI := realAPI && strings.HasPrefix(os.Getenv("REAL_API_KUBE_CONTEXT"), "kind-")
	if !kindRealAPI {
		t.Parallel()
	}
	servers := poolServers()
	servers.follow(t)
	p := newPipelineRun(t, "creating")
	p.deleteWhileCreating = true
	servers.cluster = p
	defer p.verifyBackend()
	if !realAPI {
		p.addEnv("TF_VAR_display_name", neverSettles)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
	var resumeWorker func()
	if kindRealAPI {
		resumeWorker = pauseKindWorkflowWorker(t)
	}
	// A hardware create takes about an hour, so creating holds there without a worker pause.
	p.plan("timeout", 0)
	out := p.applyExpect("timeout", 1)
	mustSay(t, "timed-out create", out, "is still being created", "The cluster isn't active.")
	row := p.observe()
	if row.State != "creating" {
		t.Fatalf("cluster state = %q when the delete flow started, want creating", row.State)
	}
	uid := row.UID
	p.ownCreated(uid)
	p.checkState(uid, "creating")
	p.requireCreates(1)

	start := p.recorder.mark()
	p.adopt()
	p.checkState(uid, "creating")
	if got := p.observe().State; got != "creating" {
		t.Fatalf("cluster state = %q before the destroy plan, want creating", got)
	}
	for _, request := range p.recorder.snapshot()[start:] {
		if request.path == p.path+"/runtime/events" {
			t.Fatalf("adoption polled the create operation: %+v", request)
		}
	}
	if resumeWorker == nil {
		p.destroy(uid)
	} else {
		p.planDestroy("destroy", uid)
		resumeWorker()
		mark := p.recorder.mark()
		p.apply("destroy")
		p.confirmDestroyed(uid, mark)
		p.requireNoManagedState()
	}
	p.requireCreates(1)
}
