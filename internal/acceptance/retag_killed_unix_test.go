//go:build unix

package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// killedChange creates a cluster using before and applies after. It stops the
// run after the platform accepts the first PATCH but before Terraform receives
// the response.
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
	p.kill(t)
	c.outlivesTheKill(clusterAddr)
	return c
}

// kill stops the apply process before inspecting the local state file. The
// CLI writes it in place, so checking while the process runs leaves a race.
func (p *interruptedPost) kill(t *testing.T) string {
	t.Helper()
	file := filepath.Join(p.c.dir, "terraform.tfstate")
	if !testwait.Within(t.Context(), 30*time.Second, 20*time.Millisecond, func(context.Context) bool {
		p.stopForStateCheck(t)
		raw, err := os.ReadFile(file)
		if os.IsNotExist(err) || err == nil && json.Valid(raw) {
			return true
		}
		p.signal(syscall.SIGCONT)
		return false
	}) {
		p.signal(syscall.SIGKILL)
		t.Fatalf("the run never finished writing its state file:\n%s", <-p.done)
	}
	p.signal(syscall.SIGKILL)
	return <-p.done
}

func (p *interruptedPost) stopForStateCheck(t *testing.T) {
	t.Helper()
	p.signal(syscall.SIGSTOP)
	var status syscall.WaitStatus
	if !testwait.Within(t.Context(), 5*time.Second, 5*time.Millisecond, func(context.Context) bool {
		pid, err := syscall.Wait4(p.pid, &status, syscall.WUNTRACED|syscall.WNOHANG, nil)
		if err != nil && err != syscall.EINTR {
			t.Fatalf("could not wait for the apply process to stop: %v", err)
		}
		// Go's BSD decoder calls a SIGSTOP report continued. Wait4 didn't
		// request continued events.
		return pid == p.pid && (status.Stopped() || status.Continued())
	}) {
		p.signal(syscall.SIGKILL)
		t.Fatal("the apply process did not stop before the state check")
	}
}

func TestStopForStateCheck(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := interruptedPost{pid: cmd.Process.Pid, signal: func(sig syscall.Signal) {
		if err := cmd.Process.Signal(sig); err != nil {
			t.Errorf("could not send %v to the child: %v", sig, err)
		}
	}}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("could not kill the child: %v", err)
		}
		var exited *exec.ExitError
		if err := cmd.Wait(); err != nil && !errors.As(err, &exited) {
			t.Errorf("could not wait for the child: %v", err)
		}
	})
	p.stopForStateCheck(t)
}

func tokenLine(token string) string {
	if token == "" {
		return ""
	}
	return fmt.Sprintf("  create_token = %q\n", token)
}

// TestAccCreateToken_KilledChange interrupts an update after the first write
// changes the token or a security group but before Terraform learns of it. The
// row's UID lets the provider recover or destroy the original cluster even if
// its token changes. A different cluster with the same name must remain
// untouched.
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
				uid := fakeUID(t, path) // A kill can leave the row without private data.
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
					// If state loses the row, the provider can use the matching token to adopt the
					// same cluster without writing to it.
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
