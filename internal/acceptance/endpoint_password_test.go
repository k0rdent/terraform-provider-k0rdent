package acceptance

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// combined runs terraform for a refusal, with its own and the provider's logs in the output.
func (c *cliRun) combined(level string, args ...string) string {
	c.t.Helper()
	cmd := c.command(append(args, "-no-color")...)
	cmd.Env = append(cmd.Env, "TF_LOG="+level)
	out, err := cmd.CombinedOutput()
	if _, exited := err.(*exec.ExitError); !exited { //nolint:errorlint // CombinedOutput returns it unwrapped
		c.t.Fatalf("terraform %v: %v, want a refusal:\n%s", args, err, out)
	}
	return string(out)
}

func TestAccProviderConfig_EndpointPasswordIsRefusedAndNotPrinted(t *testing.T) {
	fakeOnly(t, "it gives endpoints with a made-up password")
	t.Parallel()
	const password = "made-up-pa55"
	for name, endpoint := range map[string]string{
		"plain":           "https://someone:" + password + "@127.0.0.1:9",
		"with a version":  "https://someone:" + password + "@127.0.0.1:9/v1",
		"not a valid URL": "https://someone:" + password + "%zz@127.0.0.1:9",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(provider.EnvVar("ENDPOINT"), endpoint)
			c.write(fmt.Sprintf("data %q \"x\" {}\n", provider.ResourceName("regions")))
			out := c.combined("TRACE", "plan")
			mustSay(t, name, out, "The API endpoint has a user name or password in it")
			for _, secret := range []string{password, "someone"} {
				if strings.Contains(out, secret) {
					t.Errorf("the output or trace log has %q", secret)
				}
			}
		})
	}
}
