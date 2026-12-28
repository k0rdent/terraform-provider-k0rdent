package acceptance

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func webhookAdoptions(hook, adopt string, names ...string) string {
	var out strings.Builder
	for _, name := range names {
		fmt.Fprintf(&out, `
resource %q %q {
  url               = "https://hooks.example.com/%s"
  event_types       = ["ai.k0rdent.compute.cluster.created"]
  secret_wo         = sha256("acc-adoption")
  secret_wo_version = 1
%s}
`, webhookType, name, hook, adopt)
	}
	return formatHCL(out.String())
}

// Two addresses that hold one subscription would delete it for each other. One
// apply takes it over at one address only, and no later plan adds a second.
func TestAccWebhookSubscription_OneAddressAdopts(t *testing.T) {
	fakeOnly(t, "it takes a subscription out of state and back in")
	t.Parallel()
	for name, known := range map[string]bool{"known at plan": true, "known only at apply": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			hook := fmt.Sprintf("acc-one-address-%t", known)
			c.write(webhookAdoptions(hook, "", "test"))
			c.must("apply", "-auto-approve")
			address, twin := webhookType+".test", webhookType+".twin"
			id := c.cliInstance(address).Attributes.ID
			c.must("state", "rm", address)

			adopt, source := fmt.Sprintf("  adopt_uid = %q\n", id), ""
			if !known {
				adopt, source = "  adopt_uid = terraform_data.id.output\n", fmt.Sprintf("\nresource \"terraform_data\" \"id\" { input = %q }\n", id)
			}
			c.write(webhookAdoptions(hook, adopt, "test", "twin") + source)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Fatalf("both addresses adopted one subscription, exit %d:\n%s", code, out)
			}
			mustSay(t, "the refusal", out, "Error: Two addresses adopt one webhook subscription", "Nothing was sent for this address")
			held := slices.DeleteFunc(strings.Fields(c.must("state", "list")), func(row string) bool { return !strings.HasPrefix(row, webhookType) })
			if len(held) != 1 || held[0] != address && held[0] != twin || c.cliInstance(held[0]).Attributes.ID != id {
				t.Fatalf("state holds %v, want one address with %s", held, id)
			}

			out, code = c.runCode("plan")
			if code != 1 {
				t.Fatalf("a plan let a second address adopt the subscription, exit %d:\n%s", code, out)
			}
			mustSay(t, "the refusal at plan", out, "Another address already manages this webhook subscription", id)

			c.write(webhookAdoptions(hook, adopt, strings.TrimPrefix(held[0], webhookType+".")) + source)
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}
