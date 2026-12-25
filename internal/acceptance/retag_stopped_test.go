package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// An update writes a new create token to a cluster, and then the apply fails.
// The state still owns the cluster, and nobody else's token gets in.
func TestAccCreateToken_ChangeThatStops(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const token = "stopped-change-token"
	line := fmt.Sprintf("  create_token = %q\n", token)
	for _, tc := range []struct {
		name, groups string
		lost         bool
	}{{"lost", "[]", true}, {"groups", groupsBA, false}} {
		for _, then := range []string{"apply", "destroy", "foreign"} {
			t.Run(tc.name+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := "retag-" + tc.name + "-" + then
				path := clusterAPIPath(name)
				c := newCLIRun(t)
				lose := loseAnswers(t, c, path)
				c.write(markedCluster(name, "[]", ""))
				c.must("apply", "-auto-approve")
				c.write(markedCluster(name, tc.groups, line))
				lose.Store(tc.lost)
				c.step("the change that stops", 1, "", "apply", "-auto-approve")
				if got := fakeTags(t, path)[createTokenKey]; got != token {
					t.Fatalf("the cluster holds token %q", got)
				}
				switch then {
				case "apply":
					c.step("apply again", 0, "", "apply", "-auto-approve")
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				case "foreign":
					mustSend(t, http.MethodPatch, path, strings.Replace(`{"tags":{"KEY":"another-deployment"}}`, "KEY", createTokenKey, 1))
					c.step("another owner's token", 1, "create token changed", "apply", "-auto-approve")
					c.step("another owner's cluster", 1, "create token changed", "destroy", "-auto-approve")
					mustSend(t, http.MethodPatch, path, fmt.Sprintf(`{"tags":{%q:%q}}`, createTokenKey, token))
				}
				c.must("destroy", "-auto-approve")
			})
		}
	}
}
