package acceptance

import "testing"

func TestAccPipeline_RefuseAMissingOrWrongToken(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		wrong bool
		why   string
	}{
		{name: "missing", why: "it carries no create token"},
		{name: "wrong", wrong: true, why: "its create token differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, "token-"+tc.name, false)
			defer p.verifyBackend()
			fixtureToken := ""
			if tc.wrong {
				fixtureToken = pipelineRandomHex(t, 32)
			}
			uid := p.seed(fixtureToken)
			p.addEnv("TF_VAR_adopt_only", "true")
			start := p.recorder.mark()
			out, _ := p.plan("adopt", 1)
			mustSay(t, tc.name+" provenance refusal", out, tc.why,
				"pass the original `create_token`", "choose another `id`")
			p.requireNoManagedState()
			if got := p.observe().UID; got != uid {
				t.Fatalf("the refused plan changed UID from %s to %s", uid, got)
			}
			p.requireNoWrites(start, tc.name+" provenance refusal")
			p.requireCreates(1)
		})
	}
}
