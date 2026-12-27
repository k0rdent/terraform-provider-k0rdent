package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// An apply that changes the create token fails. The answer to the token write
// was lost, or an earlier change failed and the token never went out. The state
// still owns the cluster with its UID, whatever token that one has since, and no
// other cluster.
func TestAccCreateToken_ChangeThatStops(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const token = "stopped-change-token"
	line := fmt.Sprintf("  create_token = %q\n", token)
	for _, tc := range []struct {
		name, groups string
		lost         bool
	}{{"lost", "[]", true}, {"groups", groupsBA, false}} {
		for _, then := range []string{"apply", "destroy", "foreign", "foreign destroy", "another cluster"} {
			t.Run(tc.name+"/"+then, func(t *testing.T) {
				t.Parallel()
				name := "retag-" + tc.name + "-" + strings.ReplaceAll(then, " ", "-")
				path := clusterAPIPath(name)
				c := newCLIRun(t)
				lose := loseAnswers(t, c, path)
				c.write(markedCluster(name, "[]", ""))
				c.must("apply", "-auto-approve")
				held, says := token, ""
				if !tc.lost {
					says = "create token wasn't changed yet"
					held = fakeTags(t, path)[createTokenKey]
				}
				c.write(markedCluster(name, tc.groups, line))
				lose.Store(tc.lost)
				c.step("the change that stops", 1, says, "apply", "-auto-approve")
				if got := fakeTags(t, path)[createTokenKey]; got != held {
					t.Fatalf("the cluster holds token %q", got)
				}
				switch then {
				case "apply":
					c.step("apply again", 0, "", "apply", "-auto-approve")
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				case "foreign", "foreign destroy":
					uid := fakeUID(t, path)
					mustSend(t, http.MethodPatch, path, fmt.Sprintf(`{"tags":{%q:"another-deployment"}}`, createTokenKey))
					if then == "foreign destroy" {
						break
					}
					c.step("write the configured token", 0, tokenRewritten, "apply", "-auto-approve")
					if got := fakeTags(t, path)[createTokenKey]; got != token || fakeUID(t, path) != uid {
						t.Errorf("the cluster holds token %q", got)
					}
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				case "another cluster":
					uid := remadeOutside(t, clusterType, path, map[string]string{createTokenKey: "another-deployment"})
					c.onlyDropsTheRow(clusterAddr, path, uid)
					c.leaves(path, 1, setBackToken, "apply", "-auto-approve")
					c.leaves(path, 0, "", "destroy", "-auto-approve")
					return
				}
				c.deletesOnce(path)
			})
		}
	}
}
