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

func TestAccProviderConfig_EndpointSecretIsRefusedAndNotPrinted(t *testing.T) {
	fakeOnly(t, "it gives endpoints with a made-up password")
	t.Parallel()
	const (
		password = "made-up-pa55"
		signIn   = "The API endpoint has a user name or password in it"
		invalid  = "Invalid API endpoint"
	)
	for name, tc := range map[string]struct{ endpoint, says string }{
		"plain":              {"https://someone:" + password + "@127.0.0.1:9", signIn},
		"with a version":     {"https://someone:" + password + "@127.0.0.1:9/v1", signIn},
		"not a valid URL":    {"https://someone:" + password + "%zz@127.0.0.1:9", signIn},
		"query":              {"https://127.0.0.1:9?token=" + password, invalid},
		"query over http":    {"http://api.k0rdent.example?token=" + password, "The API endpoint is not encrypted"},
		"fragment":           {"https://127.0.0.1:9/#access_token=" + password, invalid},
		"escaped at sign":    {"https://someone:" + password + "%40127.0.0.1:9", invalid},
		"no host":            {"https://someone:" + password, invalid},
		"no scheme":          {"someone:" + password, invalid},
		"path and a version": {"https://127.0.0.1:9/" + password + "/v1", "API endpoint includes a version segment"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(provider.EnvVar("ENDPOINT"), tc.endpoint)
			c.write(fmt.Sprintf("data %q \"x\" {}\n", provider.ResourceName("regions")))
			out := c.combined("TRACE", "plan")
			mustSay(t, name, out, tc.says)
			for _, secret := range []string{password, "someone"} {
				if strings.Contains(out, secret) {
					t.Errorf("the output or trace log has %q", secret)
				}
			}
		})
	}
}
