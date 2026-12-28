//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// The provider reads the cluster when the write response doesn't confirm
// the token. If the token stays missing, apply reports the mismatch.
func TestAccCreateToken_AnswerWithoutTheToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers the token write in the platform's place")
	for _, how := range []string{"left out", "not kept", "queued"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			name := "last-answer-" + strings.ReplaceAll(how, " ", "-")
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			var armed *atomic.Bool
			switch how {
			case "left out":
				armed = new(atomic.Bool)
				proxyClusterRequests(t, c, func(resp *http.Response) error {
					if resp.Request.Method != http.MethodPatch || resp.Request.URL.Path != path || !armed.Load() {
						return nil
					}
					return editPipelineResponseBody(resp, func(row map[string]any) { row["tags"] = map[string]any{} })
				}, nil)
			case "not kept":
				armed = answerTokenWrite(t, c, name, http.StatusOK, nil)
			case "queued":
				armed = answerTokenWrite(t, c, name, http.StatusAccepted, map[string]string{createTokenKey: laterToken})
			}
			c.write(retagged(earlierToken).config(name))
			c.must("apply", "-auto-approve")
			uid := fakeUID(t, path)
			c.addEnv(provider.EnvVar("OPERATION_TIMEOUT"), "5s")
			c.write(retagged(laterToken).config(name))
			armed.Store(true)
			if how == "left out" {
				c.step("apply", 0, "", "apply", "-auto-approve")
			} else {
				c.step("a token that doesn't show", 1, "doesn't show the new create token yet", "apply", "-auto-approve")
				armed.Store(false)
				c.step("apply again", 0, "", "apply", "-auto-approve")
			}
			armed.Store(false)
			c.finishes(name, uid)
		})
	}
}
