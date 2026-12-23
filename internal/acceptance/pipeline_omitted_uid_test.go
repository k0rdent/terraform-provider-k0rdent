package acceptance

import (
	"net/http"
	"sync/atomic"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func pipelineCreateOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "create-omit", false)
	defer p.verifyBackend()
	out, code, _ := p.applyWithOmittedUID("")
	platform := p.observe()
	p.owned[platform.UID] = true
	p.requireActiveStateRejected(platform.UID)
	p.checkFailedApply("omitted-uid-initial", out, code, 1)
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

func pipelineAdoptOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "adopt-omit", false)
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
	out, _ := p.plan("omitted-uid-import", 1)
	p.editReads(nil)
	if !omitted.Load() {
		t.Fatal("the import never read the seeded UID")
	}
	mustSay(t, "omitted UID import refusal", out, "Cannot import a cluster without a matching ID and UID")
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
	p := newPipelineRun(t, "adopt-readback-omit", false)
	defer p.verifyBackend()
	uid := p.seed(p.token)
	p.addEnv("TF_VAR_adopt_only", "true")
	out, code, start := p.applyWithOmittedUID(uid)
	mustSay(t, "omitted UID adopt readback", out, "Could not confirm the cluster's identity", "Nothing was written", "Plan again")
	p.checkFailedApply("omitted-uid-initial", out, code, 1)
	// Core commits the import before attempting the adoption update.
	p.checkState(uid, "active", true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("adopt readback changed the platform UID from %s to %s", uid, got)
	}
	p.requireNoWrites(start, "omitted UID adopt readback")
	p.requireNoRuntimeReads(start)
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

// Require the saved import plan to identify the original cluster.
func requireAdoptionImport(t *testing.T, plan *tfjson.Plan, address, uid string) {
	t.Helper()
	changes := pipelineManagedChanges(plan)
	if len(changes) != 1 || changes[0].Address != address {
		t.Fatalf("expected a single managed change for %s", address)
	}
	change := changes[0].Change
	before, ok := change.Before.(map[string]any)
	if change.Importing == nil || !change.Actions.Update() || !ok || uid == "" || before["uid"] != uid {
		t.Fatalf("expected an import of UID %q and an adoption update at %s", uid, address)
	}
}

func (p *pipelineRun) applyWithOmittedUID(adoptUID string) (string, int, int) {
	p.t.Helper()
	start := p.recorder.mark()
	_, plan := p.plan("omitted-uid-initial", 0)
	if adoptUID != "" {
		requireAdoptionImport(p.t, plan, p.keyedAddress(), adoptUID)
		p.requireNoManagedState()
	} else {
		p.failedKeyedChange(plan)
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
	if p.checkHeldUID(uid, true).attributes.State == "active" {
		p.t.Fatal("omitted UID create recorded active state")
	}
}
