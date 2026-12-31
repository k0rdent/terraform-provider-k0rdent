package acceptance

import (
	"strings"
	"testing"
)

func TestAccWebhook_LostCreateAdviceAgreesWithNamedCandidate(t *testing.T) {
	fakeOnly(t, "it spoils the platform's create answer")
	t.Parallel()
	lost := &lostWebhook{spoil: spoiledAnswers()["garbled"]}
	c, config := newLostWebhookRun(t, lost, "lost-create-diagnostic")
	c.destroyOnCleanup()
	c.write(config)
	out, code := c.runCode("apply", "-auto-approve")
	named := adoptUIDLine.FindAllStringSubmatch(out, -1)
	if code != 1 || len(named) != 1 {
		t.Fatalf("apply exited %d and named %v, want one candidate:\n%s", code, named, out)
	}
	t.Cleanup(func() {
		if err := deleteFakeWebhook(named[0][1]); err != nil {
			t.Error(err)
		}
	})
	if _, found := webhooksAt(t, lost.url)[named[0][1]]; !found || lost.sent() != 1 {
		t.Fatalf("candidate is absent or create was sent %d times:\n%s", lost.sent(), out)
	}
	said := strings.Join(strings.Fields(out), " ")
	if strings.Contains(said, "there's no id to look it up by") ||
		!strings.Contains(said, "The create didn't return a confirmed subscription ID.") {
		t.Errorf("the warning should distinguish the lost answer from the candidate:\n%s", out)
	}
	c.write(besideWebhook("lost-create-diagnostic") +
		webhookWithoutSecret("lost-create-diagnostic", webhookOwnSecret+"  "+named[0][0]+"\n"))
	c.must("apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
}
