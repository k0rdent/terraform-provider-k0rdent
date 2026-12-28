//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccAdoptUID_ChangesOnlyTheRowAfterTheTakeover checks that `adopt_uid`
// applies to a single takeover. Once the object is in state, removing or
// restoring `adopt_uid` sends no writes to the platform.
func TestAccAdoptUID_ChangesOnlyTheRowAfterTheTakeover(t *testing.T) {
	fakeOnly(t, "it takes objects out of state and watches the requests")
	t.Parallel()
	adopts := func(k taintedKind) bool { return k.typ != vpcBindingType } // A binding has no UID of its own.
	eachTaintedKind(t, "acc-uid-gone", adopts, func(t *testing.T, c *cliRun, k taintedKind) {
		recorder := newPipelineRecorder(t, endpoint)
		c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
		c.must("apply", "-auto-approve")
		held := func() string {
			row := c.cliInstance(k.address()).Attributes
			if k.typ == webhookType {
				return row.ID // The platform gives a subscription no other UID.
			}
			return row.UID
		}
		uid := held()
		c.must("state", "rm", k.address())

		named := inLast(k.config, "  "+adoptLine(uid)+"\n")
		c.write(named)
		c.step("take the object over", 0, "1 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
		c.step("the plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
		for _, change := range []struct{ what, config string }{{"remove", k.config}, {"set", named}, {"remove again", k.config}} {
			c.write(change.config)
			sent := len(recorder.snapshot())
			c.step(change.what+" adopt_uid", 0, "0 added, 1 changed, 0 destroyed", "apply", "-auto-approve")
			for _, request := range recorder.snapshot()[sent:] {
				if request.method != http.MethodGet && !strings.HasSuffix(request.path, "/auth/token") {
					t.Errorf("%s adopt_uid sent %s %s", change.what, request.method, request.path)
				}
			}
			if got := held(); got != uid {
				t.Errorf("after the change state holds %q, want %q", got, uid)
			}
			c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
		}
		c.must("destroy", "-auto-approve")
	})
}
