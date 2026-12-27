//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// killedChange creates a cluster from before and applies after. It kills that
// run once the platform has taken its first PATCH, before Terraform hears of it.
func killedChange(t *testing.T, name, before, after string) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.write(before)
	c.must("apply", "-auto-approve")
	c.write(after)
	gate := recorder.holdAcceptedWrite(t, http.MethodPatch, clusterAPIPath(name))
	defer close(gate.release)
	p := interruptedPost{c: c}
	p.start(t)
	select {
	case <-gate.accepted:
	case out := <-p.done:
		t.Fatalf("the apply ended before it changed the cluster:\n%s", out)
	case <-time.After(time.Minute):
		t.Fatal("the change was never sent")
	}
	p.signal(syscall.SIGKILL)
	<-p.done
	c.outlivesTheKill(clusterAddr)
	return c
}

func tokenLine(token string) string {
	if token == "" {
		return ""
	}
	return fmt.Sprintf("  create_token = %q\n", token)
}

// A run is killed after its first write to a cluster whose create token changes,
// and before it saves state. That write is the token, or a group change. The
// same configuration recovers the cluster without an import, and a destroy works
// at once. The row still has the UID, so another token on that cluster is
// written over, and another cluster under the name is left alone.
func TestAccCreateToken_KilledChange(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds an answer and edits tags behind the provider")
	const token = "killed-change-token"
	for _, from := range []string{"", "earlier-token"} {
		for _, then := range []string{"apply", "norefresh", "destroy", "foreign", "foreign destroy", "another cluster", "claimed", "other config", "groups"} {
			t.Run(fmt.Sprintf("from=%q/%s", from, then), func(t *testing.T) {
				t.Parallel()
				name := strings.ReplaceAll(fmt.Sprintf("retag-kill-%t-%s", from == "", then), " ", "-")
				path := clusterAPIPath(name)
				groups := "[]"
				if then == "groups" {
					groups = onlyGroupA() // Goes out in a PATCH of its own, before the token.
				}
				config := markedCluster(name, groups, tokenLine(token))
				c := killedChange(t, name, markedCluster(name, "[]", tokenLine(from)), config)
				before := fakeTags(t, path)
				// The group change goes out first, so that kill leaves the earlier token.
				if (before[createTokenKey] == token) == (then == "groups") {
					t.Fatalf("the cluster holds %v", before)
				}
				uid := fakeUID(t, path) // The kill can cost the row its private data.
				rewrites := func(token string) {
					t.Helper()
					writes := clusterWrites(t, path, 1)
					c.step("apply over another token", 0, tokenRewritten, "apply", "-auto-approve")
					writes("the apply")
					requireToken(t, name, token)
				}
				switch then {
				case "norefresh":
					c.step("apply without a refresh", 0, "", "apply", "-auto-approve", "-refresh=false")
				case "destroy":
					c.deletesOnce(path)
					return
				case "foreign":
					setToken(t, path, "another-deployment")
					rewrites(token)
				case "foreign destroy":
					setToken(t, path, "another-deployment")
					c.deletesOnce(path, "-refresh=false")
					return
				case "another cluster":
					remadeOutside(t, clusterType, path, map[string]string{createTokenKey: "another-deployment"})
					c.onlyDropsTheRow(clusterAddr, path, uid)
					c.leaves(path, 1, "Nothing was written", "apply", "-auto-approve", "-refresh=false")
					c.leaves(path, 1, setBackToken, "apply", "-auto-approve")
					c.leaves(path, 0, "", "destroy", "-auto-approve")
					return
				case "claimed":
					// The token is the proof, so a state that lost its row takes the
					// same cluster over, and nothing is written for that.
					other := newCLIRun(t)
					other.write(config)
					unchanged := clusterWrites(t, path)
					other.must("import", securityGroupType+".a", name+"-sg-a")
					other.must("import", securityGroupType+".b", name+"-b-"+renderFailsOnce)
					other.step("take the cluster over", 0, "its create token matches", "apply", "-auto-approve")
					unchanged("the takeover")
					if got := other.heldUID(clusterType + ".test"); got != uid {
						t.Errorf("the other state took uid %s, want %s", got, uid)
					}
				case "other config":
					c.write(markedCluster(name, "[]", tokenLine("a-third-token")))
					rewrites("a-third-token")
					c.write(config)
				}
				c.step("apply again", 0, "", "apply", "-auto-approve")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				if got := c.heldUID(clusterType + ".test"); got != uid {
					t.Errorf("state went from uid %s to %s", uid, got)
				}
				// The row is bound to the UID, so another token doesn't stop a destroy.
				setToken(t, path, "another-deployment")
				c.deletesOnce(path)
			})
		}
	}
}
