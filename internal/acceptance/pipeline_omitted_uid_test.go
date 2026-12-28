package acceptance

import (
	"net/http"
	"sync/atomic"
	"testing"
)

func pipelineCreateOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "create-omit")
	defer p.verifyBackend()
	out, code, _ := p.applyWithOmittedUID("")
	platform := p.observe()
	p.ownCreated(platform.UID)
	p.requireActiveStateRejected(platform.UID)
	p.checkFailedApply("omitted-uid-initial", out, code, 1)
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

func pipelineAdoptOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "adopt-omit")
	defer p.verifyBackend()
	uid := p.seed(p.token)
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	var omitted atomic.Bool
	p.editReads(func(row map[string]any) int {
		if row["uid"] == uid {
			delete(row, "uid")
			omitted.Store(true)
		}
		return http.StatusOK
	})
	p.plan("omitted-uid", 0)
	out := p.applyExpect("omitted-uid", 1)
	p.editReads(nil)
	if !omitted.Load() {
		t.Fatal("the adoption never read the cluster")
	}
	mustSay(t, "omitted UID refusal", out, "Could not confirm the cluster's identity")
	p.requireNoManagedState()
	p.requireNoWrites(start, "omitted UID adoption")
	p.requireNoRuntimeReads(start)
	if got := p.observe().UID; got != uid {
		t.Fatalf("refused adoption changed the platform UID from %s to %s", uid, got)
	}
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

func pipelineAdoptReadbackOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "adopt-readback-omit")
	defer p.verifyBackend()
	uid := p.seed(p.token)
	p.addEnv("TF_VAR_adopt_only", "true")
	out, code, start := p.applyWithOmittedUID(uid)
	mustSay(t, "omitted UID adopt readback", out, "Could not confirm the cluster's identity", "Nothing was written", "Plan again")
	p.checkFailedApply("omitted-uid-initial", out, code, 1)
	p.requireNoManagedState()
	if got := p.observe().UID; got != uid {
		t.Fatalf("adopt readback changed the platform UID from %s to %s", uid, got)
	}
	p.requireNoWrites(start, "omitted UID adopt readback")
	p.requireNoRuntimeReads(start)
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

func (p *pipelineRun) applyWithOmittedUID(adoptUID string) (string, int, int) {
	p.t.Helper()
	start := p.recorder.mark()
	if adoptUID != "" {
		p.planAdoption("omitted-uid-initial", adoptUID)
	} else {
		_, plan := p.plan("omitted-uid-initial", 0)
		p.onlyChange(plan)
	}
	var reads, omissions atomic.Int32
	p.editReads(func(row map[string]any) int {
		n := reads.Add(1)
		if adoptUID != "" && (n != 2 || row["uid"] != adoptUID || row["state"] != "active") {
			return http.StatusOK
		}
		delete(row, "uid")
		omissions.Add(1)
		return http.StatusOK
	})
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", "omitted-uid-initial.tfplan")
	p.editReads(nil)
	if adoptUID != "" && reads.Load() != 2 {
		p.t.Fatalf("adoption apply made %d successful cluster reads, want two reads", reads.Load())
	}
	if omissions.Load() == 0 {
		p.t.Fatal("omitted UID fixture never fired")
	}
	p.t.Logf("omitted UID on %d reads", omissions.Load())
	return out, code, start
}

func (p *pipelineRun) requireActiveStateRejected(uid string) {
	p.t.Helper()
	if p.checkHeldUID(uid).attributes.State == "active" {
		p.t.Fatal("omitted UID create recorded active state")
	}
}
