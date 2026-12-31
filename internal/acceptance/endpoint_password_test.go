package acceptance

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// combined runs Terraform expecting a refusal and captures both CLI and
// provider logs.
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
	password := rand.Text()
	const (
		signIn  = "The API endpoint has a user name or password in it"
		invalid = "Invalid API endpoint"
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

// A request error names the URL, and a gateway can carry a token in its path.
func TestAccProviderConfig_EndpointPathIsNotPrinted(t *testing.T) {
	fakeOnly(t, "it gives an endpoint nothing listens on")
	t.Parallel()
	secret := rand.Text()
	c := newCLIRun(t)
	c.addEnv(provider.EnvVar("ENDPOINT"), "https://127.0.0.1:9/gateway/"+secret)
	c.write(fmt.Sprintf("data %q \"x\" {}\n", provider.ResourceName("regions")))
	out := c.combined("TRACE", "plan")
	mustSay(t, "unreachable endpoint", out, "https://127.0.0.1:9/[REDACTED]/v1/")
	if strings.Contains(out, secret) {
		t.Error("the output or trace log has the endpoint's path")
	}
}

// A refused redirect, a retry, and a gateway's own answer name the path without
// the host.
func TestAccProviderConfig_EndpointPathIsNotPrintedWithoutItsHost(t *testing.T) {
	fakeOnly(t, "it serves a gateway's answers")
	t.Parallel()
	secret := rand.Text()
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		says   string
	}{
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		}, "from POST /[REDACTED]/v1/"},
		"gateway's text": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"message":"no route matches %s"}`, r.URL.Path)
		}, "no route matches /[REDACTED]/v1/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Bool
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !asked.Swap(true) {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				tc.answer(w, r)
			}))
			t.Cleanup(gateway.Close)
			c := newCLIRun(t)
			c.addEnv(provider.EnvVar("ENDPOINT"), gateway.URL+"/gateway/"+secret)
			c.write(fmt.Sprintf("data %q \"x\" {}\n", provider.ResourceName("regions")))
			out := c.combined("TRACE", "plan")
			mustSay(t, name, strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " "), tc.says)
			mustSay(t, name, out, "waiting before retrying")
			for line := range strings.SplitSeq(out, "\n") {
				if strings.Contains(line, secret) {
					t.Errorf("the output or trace log has the endpoint's path: %.300s", line)
				}
			}
		})
	}
}
