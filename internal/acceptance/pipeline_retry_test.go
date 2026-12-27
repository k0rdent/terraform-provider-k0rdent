package acceptance

import (
	"fmt"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
)

func pipelineTimedOutCreate(t *testing.T, id string) (*pipelineRun, string) {
	t.Helper()
	p := newPipelineRun(t, id, false)
	if !realAPI {
		p.addEnv("TF_VAR_display_name", createsSlowly)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
	p.plan("timeout", 0)
	pipelineRequireWaitFailure(t, "timed-out create", p.applyExpect("timeout", 1))
	row := p.observe()
	uid := row.UID
	p.owned[uid] = true
	p.checkState(uid, "creating", true)
	p.requireCreates(1)
	return p, uid
}

func pipelineRequireWaitFailure(t *testing.T, step, out string) {
	t.Helper()
	mustSay(t, step, out, "Resource postcondition failed", "is still being created", "The cluster isn't active.")
}

func pipelineRequireRetryWait(t *testing.T, label string, plan *tfjson.Plan) {
	t.Helper()
	actions := pipelineActions(plan)
	changes := pipelineManagedChanges(plan)
	valid := len(actions) == 1 && actions[0] == "update" && len(changes) == 1
	var afterUnknown any
	if len(changes) == 1 {
		afterUnknown = changes[0].Change.AfterUnknown
		unknown, ok := afterUnknown.(map[string]any)
		valid = valid && ok && unknown["state"] == true
	}
	if !valid {
		t.Fatalf("%s didn't plan an in-place wait with unknown state: actions = %v, after_unknown = %v",
			label, actions, afterUnknown)
	}
}

func pipelineFinishRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	p.checkState(uid, "active", true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("retry changed the platform UID from %s to %s", uid, got)
	}
	out, plan := p.plan("empty", 0, "-detailed-exitcode")
	p.requireActions("empty", plan)
	mustSay(t, "plan after recovery", out, "No changes.")
	p.requireCreates(1)
	p.adopt()
	p.destroy(1, uid)
}

func TestAccPipeline_RetryWhileCreating(t *testing.T) {
	t.Parallel()
	p, uid := pipelineTimedOutCreate(t, "retry-creating")
	defer p.verifyBackend()
	if got := p.observe().State; got != "creating" {
		t.Fatalf("cluster state = %q before the first retry, want %q", got, "creating")
	}

	deadline := pipelineDeadline(t)
	for attempt := 1; time.Now().Before(deadline); attempt++ {
		label := fmt.Sprintf("retry-%d", attempt)
		out, plan := p.plan(label, 0)
		actions := pipelineActions(plan)
		if attempt == 1 || len(actions) != 0 {
			pipelineRequireRetryWait(t, label, plan)
		} else {
			mustSay(t, "settled retry", out, "No changes.")
		}

		out, code := p.runUnthrottled(func() {}, "apply", "-input=false", label+".tfplan")
		p.t.Logf("terraform apply retry %d\n%s", attempt, out)
		if code != 0 && code != 1 {
			t.Fatalf("terraform apply %s exited %d, want 0 or 1:\n%s", label, code, out)
		}
		p.requireNoManualRecovery("apply "+label, out)
		p.requireCreates(1)
		if code == 0 {
			pipelineFinishRetry(t, p, uid)
			return
		}
		pipelineRequireWaitFailure(t, "timed-out "+label, out)
		p.checkState(uid, "creating", true)
		if got := p.observe().UID; got != uid {
			t.Fatalf("timed-out %s changed the platform UID from %s to %s", label, uid, got)
		}
	}
	t.Fatal("the create didn't settle within the retry window")
}

func pipelineRequireSettledRetry(t *testing.T, p *pipelineRun, uid string) {
	t.Helper()
	settled := p.wait("active")
	if settled.UID != uid {
		t.Fatalf("settled create changed the platform UID from %s to %s", uid, settled.UID)
	}
	out, plan := p.plan("retry", 0)
	p.requireActions("settled retry", plan)
	mustSay(t, "settled retry", out, "No changes.")
	p.apply("retry")
}
