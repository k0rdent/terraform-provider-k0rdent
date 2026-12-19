package acceptance

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func webhookWithoutSecret(name, lines string) string {
	return formatHCL(fmt.Sprintf(`
resource %q "test" {
  url         = "https://hooks.example.com/%s"
  event_types = ["ai.k0rdent.compute.cluster.created"]
%s}
`, webhookType, name, lines))
}

// An imported subscription needs no secret in its configuration. Its
// replacement does, and a tainted one is planned as a create.
func TestAccWebhookSubscription_TaintedWithoutASecret(t *testing.T) {
	fakeOnly(t, "it records the writes of a refused replacement")
	t.Parallel()
	const secret = `  secret_wo         = sha256("acc-no-secret")
  secret_wo_version = 1
`
	const cbd = "  lifecycle { create_before_destroy = true }\n"
	for name, lifecycle := range map[string]string{"destroy-first": "", "create-first": cbd} {
		for _, saved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/saved=%t", name, saved), func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				recorder := newPipelineRecorder(t, endpoint)
				c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
				hook := fmt.Sprintf("acc-no-secret-%s-%t", name, saved)
				c.write(webhookWithoutSecret(hook, secret))
				c.must("apply", "-auto-approve")
				address := webhookType + ".test"
				id := c.cliInstance(address).Attributes.ID
				c.must("state", "rm", address)
				c.write(webhookWithoutSecret(hook, lifecycle))
				c.must("import", address, id)
				c.must("taint", address)

				mark := recorder.mark()
				args := []string{"apply", "-auto-approve"}
				if saved {
					mustSay(t, "the plan", c.must("plan", "-out=r.tfplan"), "A new subscription needs a signing secret")
					args = []string{"apply", "r.tfplan"}
				}
				out, code := c.runCode(args...)
				if code != 1 {
					t.Errorf("the replacement without a secret exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "the refusal", out, "A new subscription needs a signing secret", "`secret_wo`")
				requireNoSubscriptionWrites(t, recorder, mark)
				if got := c.cliInstance(address).Attributes.ID; got != id {
					t.Errorf("state holds %q after the refusal, want %q", got, id)
				}
				c.must("destroy", "-auto-approve")
			})
		}
	}
}

// A create that lacks the secret stops before its POST, and doesn't keep a
// destroy from removing the rest.
func TestAccWebhookSubscription_CreateWithoutASecret(t *testing.T) {
	fakeOnly(t, "it records the writes of a refused create")
	t.Parallel()
	c := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.write(webhookWithoutSecret("acc-no-secret-create", "") + "\nresource \"terraform_data\" \"other\" {}\n")
	mustSay(t, "the plan", c.must("plan"), "A new subscription needs a signing secret")
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Errorf("the create without a secret exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the refusal", out, "Error: A new subscription needs a signing secret", "No create request was sent", "Terraform 1.11")
	requireNoSubscriptionWrites(t, recorder, 0)
	c.must("destroy", "-auto-approve")
}

func requireNoSubscriptionWrites(t *testing.T, recorder *pipelineRecorder, mark int) {
	t.Helper()
	for _, row := range recorder.snapshot()[mark:] {
		if row.path != "/v1/regions/global/auth/token" && row.method != http.MethodGet {
			t.Errorf("the refusal sent %s %s (HTTP %d)", row.method, row.path, row.status)
		}
	}
}
