package acceptance

import (
	"fmt"
	"testing"
)

// adoptedWebhook is a subscription that its address took over, next to one that
// has nothing to do with it.
func adoptedWebhook(t *testing.T, hook string) (m *stoppedWebhookMove, at func(url, extra string) string) {
	t.Helper()
	fakeOnly(t, "it takes a subscription out of state and back in")
	m = &stoppedWebhookMove{c: newCLIRun(t), hook: hook}
	m.c.write(m.bystander() + webhookAdoptions(hook, "", "test"))
	m.c.must("apply", "-auto-approve")
	address := webhookType + ".test"
	m.id = m.c.cliInstance(address).Attributes.ID
	m.other = m.c.cliInstance(webhookType + ".other").Attributes.ID
	m.recorder, _ = recordGeneratedCreates(t, m.c, webhookCollection)
	m.c.must("state", "rm", address)
	at = func(url, extra string) string {
		return m.bystander() + webhookAdoptions(hook+url, fmt.Sprintf("  adopt_uid = %q\n%s", m.id, extra), "test")
	}
	m.c.write(at("", ""))
	m.c.must("apply", "-auto-approve")
	if got := m.c.cliInstance(address).Attributes.ID; got != m.id {
		t.Fatalf("the takeover recorded %s, want %s", got, m.id)
	}
	return m, at
}

// `adopt_uid` can stay in the configuration after the takeover. Once a
// replacement has deleted that subscription, it names nothing, and later
// replacements must work as if it weren't there.
func TestAccWebhookSubscription_KeptAdoptUIDReplacesAgain(t *testing.T) {
	t.Parallel()
	address := webhookType + ".test"
	for name, apply := range map[string]func(*cliRun){
		"direct":          func(c *cliRun) { c.must("apply", "-auto-approve") },
		"without-refresh": func(c *cliRun) { c.must("apply", "-auto-approve", "-refresh=false") },
		"saved-plan": func(c *cliRun) {
			c.must("plan", "-out=p")
			c.must("apply", "p")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, at := adoptedWebhook(t, "acc-kept-adopt-"+name)
			for _, url := range []string{"-two", "-three", "-four"} {
				before := m.c.cliInstance(address).Attributes.ID
				m.c.write(at(url, ""))
				apply(m.c)
				now := m.c.cliInstance(address).Attributes.ID
				if now == before || m.deletes(before) != 1 {
					t.Fatalf("%s: the replacement of %s gave %s and sent %d deletes", url, before, now, m.deletes(before))
				}
				m.requireAlive(t, now)
				m.c.must("plan", "-detailed-exitcode")
			}
			before := m.c.cliInstance(address).Attributes.ID
			m.c.must("apply", "-auto-approve", "-replace="+address)
			if m.deletes(before) != 1 {
				t.Fatalf("-replace sent %d deletes of %s", m.deletes(before), before)
			}
			m.requireAlive(t, m.c.cliInstance(address).Attributes.ID)

			// Terraform hands over no private data for a tainted row, so its
			// replacement still stops before the delete. The error says to remove `adopt_uid`.
			before = m.c.cliInstance(address).Attributes.ID
			m.c.must("taint", address)
			out, code := m.c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Fatalf("the tainted replacement exited %d:\n%s", code, out)
			}
			mustSay(t, "the refusal", out, "No delete was sent", "If it's gone, remove `adopt_uid` to create another")
			m.requireAlive(t, before)
			m.c.write(m.bystander() + webhookAdoptions(m.hook+"-four", "", "test"))
			m.c.must("apply", "-auto-approve")
			m.c.must("plan", "-detailed-exitcode")
			m.requireAlive(t, m.c.cliInstance(address).Attributes.ID)
			m.c.must("destroy", "-auto-approve")
			requireNoManagedState(t, m.c)
		})
	}
}
