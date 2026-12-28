package acceptance

import (
	"net/http"
	"testing"
)

func TestAccPipeline_TokenToAnOlderCluster(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "older-token")
	defer p.verifyBackend()
	// The older token must be the one state actually holds. An external
	// tag replacement would invalidate both the token and the receipt.
	old := pipelineRandomHex(t, 32)
	p.addEnv("TF_VAR_create_token", old)
	uid := p.create()
	p.addEnv("TF_VAR_create_token", p.token)
	if got := p.observe().Tags[createTokenKey]; got != old {
		t.Fatalf("the fixture token = %q, want the older token", got)
	}
	out, plan := p.plan("retag", 0)
	p.requireActions("retag", plan, "update")
	mustSay(t, "retag plan", out, "create token tag will be written")
	start := p.recorder.mark()
	p.apply("retag")
	var patches []pipelineRequest
	for _, write := range p.recorder.writesSince(start) {
		if write.method == http.MethodPatch {
			patches = append(patches, write)
		}
	}
	if len(patches) != 1 || patches[0].path != p.path || patches[0].status != http.StatusOK && patches[0].status != http.StatusAccepted {
		t.Fatalf("retag PATCH answers = %+v, want one accepted answer", patches)
	}
	row := p.observe()
	if row.UID != uid || row.Tags[createTokenKey] != p.token {
		t.Fatalf("retagged cluster has UID %q and the configured token = %t, want UID %q and the token written",
			row.UID, row.Tags[createTokenKey] == p.token, uid)
	}
	_, settled := p.plan("settled", 0)
	p.requireActions("settled", settled)
	p.expect(0, "state", "rm", p.address())
	p.requireNoManagedState()
	start = p.recorder.mark()
	p.planAdoption("recover", uid)
	p.apply("recover")
	p.requireNoWrites(start, "recovery adoption")
	p.checkState(uid, "active")
	p.destroy(uid)
	p.requireCreates(1)
}
