package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccPipeline_TakenIDSecondState(t *testing.T) { //nolint:paralleltest // The owned fixture takes its turn holding capacity on a real API.
	if !realAPI {
		t.Parallel()
	}
	owner := newPipelineRun(t, "taken-id", false)
	defer owner.verifyBackend()
	if realAPI {
		// The API checks quota before it checks the cluster ID. Leave room for
		// the duplicate request to reach the ID check while the owner is active.
		owner.pinPipelineWorkerCounts(0, 0)
	}
	uid := owner.create(true)
	if realAPI && owner.timing.cluster.nodesIn(accWorkerPool) > 0 {
		t.Fatal("the duplicate-ID fixture needs an active cluster with zero workers")
	}
	before := owner.savedBackendState()

	other := owner.newDirectory()
	other.backend = newPipelineStateBackend(t)
	other.backend.attach(other.cliRun, "/"+other.name)
	// Omit the durable token. This is a second configuration, not an attempt
	// to recover the first one's interrupted create.
	writeFile(t, filepath.Join(other.dir, "without_token_override.tf"),
		fmt.Sprintf("resource %q %q { create_token = null }\n", clusterType, "test"))
	other.init()
	defer other.verifyBackend()
	other.requireNoManagedState()

	start := other.recorder.mark()
	// This legacy warning includes import advice for an unmanaged cluster.
	// The normal pipeline plan helper rejects that advice on recovery paths.
	out := other.expect(0, "plan", "-input=false", "-out=taken.tfplan")
	other.requireActions("second state", other.readSavedPlan("taken"), "create")
	mustSay(t, "second state's plan", out, "1 to add, 0 to change, 0 to destroy",
		"Replacement can destroy the held object", "If this state doesn't hold it",
		`the create fails with "already exists" and nothing is deleted`)
	other.requireNoWrites(start, "second state's plan")

	out = other.expect(1, "apply", "-input=false", "taken.tfplan")
	mustSay(t, "second state's apply", out, "already exists", "answered 409", "it is not taken over")
	// The provider can summarize a 409 as a taken ID after reading the owner.
	// The platform's own error must also say it refused a duplicate.
	_, refusal, found := strings.Cut(out, "The platform answered 409 Conflict.")
	if !found || !strings.Contains(refusal, "already exists") {
		t.Fatalf("the platform's refusal does not identify a duplicate ID:\n%s", out)
	}
	other.requireWrites(start, "second state's write sequence",
		pipelineRequest{method: http.MethodPost, path: clusterCollection, status: http.StatusConflict})
	other.requireNoManagedState()

	if owner.savedBackendState() != before {
		t.Fatal("the second state's apply changed the original HTTP state")
	}
	if owner.checkDisplay(uid, owner.name).Tags[createTokenKey] != owner.token {
		t.Fatal("the second state's apply changed the platform's create token")
	}
	out, plan := owner.plan("still-held", 0, "-detailed-exitcode")
	owner.requireActions("original state's replan", plan)
	mustSay(t, "original state's replan", out, "No changes.")
	owner.requireCreates(2)
	owner.destroy(1, uid)
}
