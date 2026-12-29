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
		{name: "wrong", wrong: true, why: "its create token does not exactly match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, "token-"+tc.name)
			defer p.verifyBackend()
			fixtureToken := ""
			if tc.wrong {
				fixtureToken = pipelineRandomHex(t, 32)
			}
			uid := p.seed(fixtureToken)
			p.recordsNothing("adopt", "Nothing shows that cluster", tc.why, "choose another `id`")
			if got := p.observe().UID; got != uid {
				t.Fatalf("the teardown changed UID from %s to %s", uid, got)
			}
			p.requireCreates(1)
		})
	}
}
