package acceptance

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestAccPipeline_TakenIDSecondState(t *testing.T) { //nolint:paralleltest // The owned fixture takes its turn holding capacity on a real API.
	if !realAPI {
		t.Parallel()
	}
	owner := newPipelineRun(t, "taken-id")
	defer owner.verifyBackend()
	if realAPI {
		// Nothing here needs a worker on a real API.
		owner.pinPipelineWorkerCounts(0, 0)
	}
	uid := owner.create()
	if realAPI && owner.timing.cluster.nodesIn(accWorkerPool) > 0 {
		t.Fatal("the duplicate-ID fixture needs an active cluster with zero workers")
	}
	owner.refuseTakenID(uid, owner.name)
	owner.requireCreates(1)
	owner.destroy(uid)
}

// refuseTakenID applies a create for this run's ID from a second state, and checks
// that nothing is sent and the first state and its cluster stay as they were. The
// first state has to match its configuration.
func (p *pipelineRun) refuseTakenID(uid, display string) {
	p.t.Helper()
	before := p.savedBackendState()

	other := p.newDirectory()
	other.backend = newPipelineStateBackend(p.t)
	other.backend.attach(other.cliRun, "/"+other.name)
	if realAPI {
		// No create should go out. The API checks quota before the cluster ID, so
		// ask for as few nodes as a cluster can have. One sent by mistake then
		// reaches the ID check.
		other.pinPipelineWorkerCounts(0, 0)
	}
	// Omit the durable token. This is a second configuration, not an attempt
	// to recover the first one's interrupted create.
	writeFile(p.t, filepath.Join(other.dir, "without_token_override.tf"),
		fmt.Sprintf("resource %q %q { create_token = null }\n", clusterType, "test"))
	other.init()
	defer other.verifyBackend()
	other.requireNoManagedState()

	start := other.recorder.mark()
	// This warning has advice for an unmanaged cluster. The normal pipeline plan
	// helper rejects that advice on recovery paths.
	out := other.expect(0, "plan", "-input=false", "-out=taken.tfplan")
	other.requireActions("second state", other.readSavedPlan("taken"), "create")
	mustSay(p.t, "second state's plan", out, "1 to add, 0 to change, 0 to destroy",
		"Replacement can destroy the held object", "If this state doesn't hold it",
		`the create fails with "already exists" and nothing is deleted`)
	other.requireNoWrites(start, "second state's plan")

	// The apply reads the name before it creates, so no create goes out for the
	// platform to refuse.
	out = other.expect(1, "apply", "-input=false", "taken.tfplan")
	mustSay(p.t, "second state's apply", out, "already exists", "was stopped before sending it", "it is not taken over",
		"If another configuration or workspace manages it, choose another `id` for this one", adoptLine(uid))
	other.requireNoWrites(start, "second state's plan and apply")
	other.requireNoManagedState()

	if p.savedBackendState() != before {
		p.t.Fatal("the second state's apply changed the original HTTP state")
	}
	if p.checkDisplay(uid, display).Tags[createTokenKey] != p.token {
		p.t.Fatal("the second state's apply changed the platform's create token")
	}
	out, plan := p.plan("still-held", 0, "-detailed-exitcode")
	p.requireActions("original state's replan", plan)
	mustSay(p.t, "original state's replan", out, "No changes.")
}
