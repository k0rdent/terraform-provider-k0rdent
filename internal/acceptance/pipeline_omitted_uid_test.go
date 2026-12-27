package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func pipelineCreateOmittedUID(t *testing.T) {
	p := newPipelineRun(t, "create-omit", false)
	defer p.verifyBackend()
	out, code, _ := p.applyWithOmittedUID(1)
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
	uid := p.seedDirectAdoption()
	out, code, start := p.applyWithOmittedUID(2)
	mustSay(t, "omitted UID adoption refusal", out, "Nothing was adopted. Plan again")
	p.checkFailedApply("omitted-uid-initial", out, code, 1)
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
	uid := p.seedDirectAdoption()
	out, code, start := p.applyWithOmittedUID(4)
	mustSay(t, "omitted UID adopt readback", out, "Warning: Could not confirm the cluster after create", "Could not confirm the cluster's identity")
	p.checkFailedApply("omitted-uid-initial", out, code, 0)
	p.checkHeldUID(uid, true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("adopt readback changed the platform UID from %s to %s", uid, got)
	}
	_, plan := p.plan("omitted-uid-adopt-again", 0)
	if actions := pipelineActions(plan); len(actions) > 1 || len(actions) == 1 && actions[0] != "update" {
		t.Fatalf("adopt plan after a readback refusal didn't keep the cluster: %v", actions)
	}
	p.failedKeyedChange(plan)
	p.requireNoWrites(start, "omitted UID adopt readback")
	p.requireNoRuntimeReads(start)
	p.requireCreates(1)
	p.cleanup()
	p.require404()
}

func (p *pipelineRun) seedDirectAdoption() string {
	p.t.Helper()
	// Use the resource's adopt-only Create path rather than the guide's import
	// block. Keep the same keyed address as the other pipeline cases.
	resource := fmt.Sprintf("resource %q \"test\" {\n", clusterType)
	config := strings.Replace(pipelineModuleConfig(true), resource,
		resource+"  for_each          = toset([var.cluster_id])\n", 1)
	config += fmt.Sprintf("\nprovider %q {\n  endpoint = %q\n}\n", provider.ProviderTypeName, p.recorder.endpoint)
	writeFile(p.t, filepath.Join(p.dir, "main.tf"), config)
	uid := p.seed(p.token)
	p.addEnv("TF_VAR_adopt_only", "true")
	return uid
}

func (p *pipelineRun) applyWithOmittedUID(first int) (string, int, int) {
	p.t.Helper()
	start := p.recorder.mark()
	_, plan := p.plan("omitted-uid-initial", 0)
	p.failedKeyedChange(plan)
	reads, omissions := 0, 0
	p.editReads(func(row map[string]any) int {
		reads++
		if reads >= first {
			delete(row, "uid")
			omissions++
		}
		return http.StatusOK
	})
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", "omitted-uid-initial.tfplan")
	p.editReads(nil)
	if omissions == 0 {
		p.t.Fatalf("omitted UID fixture never fired in %d reads (starts at %d)", reads, first)
	}
	p.t.Logf("omitted UID fixture: %d of %d reads, starting at read %d", omissions, reads, first)
	return out, code, start
}

func (p *pipelineRun) requireActiveStateRejected(uid string) {
	p.t.Helper()
	if p.checkHeldUID(uid, true).attributes.State == "active" {
		p.t.Fatal("omitted UID create recorded active state")
	}
}
