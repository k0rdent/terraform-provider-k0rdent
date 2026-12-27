package acceptance

import "testing"

func TestAccPipeline_LeaveAReusedNameAlone(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "reused-name", false)
	defer p.verifyBackend()
	original := p.create(true)
	p.delete(original)
	replacement := p.seed(pipelineRandomHex(t, 32))
	if replacement == original {
		t.Fatalf("the replacement reused the original UID %s", original)
	}

	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, _ := p.plan("adopt", 1)
	mustSay(t, "reused-name refusal", out, "different provenance", original, replacement)
	rows := p.state()
	if len(rows) > 1 || len(rows) == 1 && rows[0].attributes.UID != original {
		t.Fatalf("refused replacement reached state: %+v, want empty state or only original UID %s", rows, original)
	}
	if got := p.observe().UID; got != replacement {
		t.Fatalf("the refused plan changed the replacement UID from %s to %s", replacement, got)
	}
	p.requireNoWrites(start, "reused-name refusal")
	p.requireCreates(2)
}

func TestAccPipeline_SavedDestroyLeavesAReusedName(t *testing.T) { //nolint:paralleltest // Both fixtures need an exclusive turn holding capacity on a real API.
	if !realAPI {
		t.Parallel()
	}
	p := newPipelineRun(t, "saved-destroy-reuse", false)
	defer p.verifyBackend()
	original := p.seed(p.token)

	p.addEnv("TF_VAR_adopt_only", "true")
	p.requireNoManagedState()
	start := p.recorder.mark()
	_, plan := p.plan("adopt-original", 0)
	changes := pipelineManagedChanges(plan)
	if len(changes) != 1 || changes[0].Address != p.keyedAddress() || changes[0].Change.Importing == nil {
		t.Fatalf("fresh state did not plan to adopt %s", p.keyedAddress())
	}
	p.apply("adopt-original")
	p.requireNoWrites(start, "adoption of the original cluster")
	p.checkState(original, "active", true)
	p.planDestroy("saved-destroy", original)

	p.delete(original)
	replacementToken := pipelineRandomHex(t, 32)
	replacement := p.seed(replacementToken)
	if replacement == original {
		t.Fatalf("the replacement reused the adopted UID %s", original)
	}

	start = p.recorder.mark()
	out := p.apply("saved-destroy")
	p.requireNoManagedState()
	p.requireNoWrites(start, "saved destroy over a reused name")
	mustSay(t, "saved destroy", out, "is another cluster now", original, replacement, "sent nothing to it")
	row := p.observe()
	if row.UID != replacement || row.State != "active" || row.Tags[createTokenKey] != replacementToken {
		t.Fatalf("saved destroy changed the replacement: UID %s, state %s, want UID %s and active with its create token",
			row.UID, row.State, replacement)
	}
	p.requireCreates(2)
	p.delete(replacement)
}
