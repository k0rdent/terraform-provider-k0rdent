package acceptance

import "testing"

func TestAccPipelineLeaveAReusedNameAlone(t *testing.T) {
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
