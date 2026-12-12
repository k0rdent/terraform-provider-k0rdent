//go:build unix

package acceptance

import (
	"net/http"
	"testing"
)

func TestAccPipelineKilledUpdate(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the interrupted update sets the fake's worker pool size")
	p := newPipelineRun(t, "killed-update", false)
	defer p.verifyBackend()
	uid := p.create(true)
	before := p.savedBackendState()

	// Metadata is sent before scaling. Kill after the fake accepts the rename
	// and before the provider receives the answer or can send the scale.
	display := p.name + "-renamed"
	p.addEnv("TF_VAR_display_name", display)
	p.addEnv("TF_VAR_node_pool", string(mustJSON(t, map[string]map[string]int{accWorkerPool: {"node_count": 3}})))
	_, plan := p.plan("interrupted-update", 0)
	p.requireActions("interrupted update", plan, "update")
	start := p.recorder.mark()
	p.applyKilled("interrupted-update", http.MethodPatch, p.path)
	p.requireWrites(start, "interrupted update write sequence",
		pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK})
	row := p.observe()
	if workers := row.nodesIn(accWorkerPool); row.UID != uid || row.DisplayName != display || workers != 2 || row.State != "active" {
		t.Fatalf("interrupted update platform UID, display, workers and state = %s %q %d %s, want %s %q 2 active",
			row.UID, row.DisplayName, workers, row.State, uid, display)
	}
	if p.savedBackendState() != before {
		t.Fatal("the killed update changed the last saved HTTP state")
	}
	p.reclaimBackendLock()

	recovery := p.freshWorkingDirectory()
	if recovered := recovery.checkState(uid, "active", true).attributes.DisplayName; recovered != p.name {
		t.Fatalf("fresh CLI pulled display name %q before refresh, want %q from the last saved state", recovered, p.name)
	}
	start = p.recorder.mark()
	_, plan = recovery.plan("finish-update", 0)
	recovery.requireActions("update recovery", plan, "update")
	recovery.apply("finish-update")
	recovery.requireWrites(start, "recovery write sequence",
		pipelineRequest{method: http.MethodPost, path: p.path + "/scale", status: http.StatusOK})
	row = recovery.checkDisplay(uid, display)
	if workers := row.nodesIn(accWorkerPool); workers != 3 || row.Tags[createTokenKey] != p.token {
		t.Fatalf("recovery platform workers = %d, want 3, and original token matches = %t, want true",
			workers, row.Tags[createTokenKey] == p.token)
	}
	out, plan := recovery.plan("settled-update", 0, "-detailed-exitcode")
	recovery.requireActions("settled update", plan)
	mustSay(t, "settled update", out, "No changes.")

	recovery.adopt()
	start = p.recorder.mark()
	recovery.destroy(1, uid)
	recovery.requireWrites(start, "recovered destroy write sequence",
		pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent})
	recovery.requireCreates(1)
}
