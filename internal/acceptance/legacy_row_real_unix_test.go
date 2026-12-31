//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// stoppedFirstRelease runs the published v0.1.0 until the platform has taken
// its update of the object, then sends SIGTERM to Terraform and the provider
// as a pipeline does. The run goes on with this build.
//
// The v0.1.0 provider can still answer as Terraform and the provider stop.
// If the state entry keeps its UID, restore the prior setting and retry the
// interruption.
func stoppedFirstRelease(t *testing.T, c *cliRun, mirror string, k rowKind, name string, rest string) {
	t.Helper()
	path, candidate := k.path(name), c.rc
	c.rc = mirror
	var held atomic.Pointer[heldUpdate]
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == path && strings.Contains(resp.Request.UserAgent(), "/0.1.0") {
			if stop := held.Swap(nil); stop != nil {
				close(stop.seen)
				<-stop.release
			}
		}
		return nil
	}, nil)
	c.write(k.config(name, "before") + rest)
	c.must("init")
	const attempts = 6
	for attempt := 1; ; attempt++ {
		c.write(k.config(name, "before") + rest)
		c.must("apply", "-auto-approve")
		c.write(k.config(name, "after") + rest)
		stop := &heldUpdate{seen: make(chan struct{}), release: make(chan struct{})}
		held.Store(stop)
		out := stopFirstReleaseUpdate(t, c, stop)
		private := c.privateState(k.address())
		if len(private) == 0 {
			break
		}
		if attempt == attempts {
			t.Fatalf("v0.1.0 kept private data %v in each of %d stopped runs, want a row without a UID:\n%s", private, attempts, out)
		}
		t.Logf("stopped run %d of v0.1.0 kept the UID, trying again", attempt)
		awaitSettled(t, path)
	}
	c.rc = candidate
}

// heldUpdate is an update that the platform took, with its answer held back.
type heldUpdate struct{ seen, release chan struct{} }

func stopFirstReleaseUpdate(t *testing.T, c *cliRun, stop *heldUpdate) string {
	t.Helper()
	out, err := c.runWithCoreFirstInterruption(func(cmd *exec.Cmd, exited <-chan struct{}) {
		defer close(stop.release)
		select {
		case <-stop.seen:
		case <-exited:
			t.Error("the update ended before it could be stopped")
			return
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		<-exited
	}, "apply", "-auto-approve", "-no-color")
	if err == nil {
		t.Fatalf("the stopped update succeeded:\n%s", out)
	}
	return out
}

// Rows that a stopped run of the published v0.1.0 left, not an edited state.
// They hold nothing that tells the object from a later one with the same ID and
// settings, so the plan names the settings that differ.
func TestAccRowWithoutUID_FromTheReleaseWarnsOfAnotherObject(t *testing.T) {
	t.Parallel()
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, "it replaces the object outside Terraform")
	const foreign, assumed = "The object under this ID may not be yours", "Took the object under this ID for the one in state"
	mirror := mirrorRelease(t, "0.1.0")
	bodies := map[string]string{
		networkType:       `{"id":%q,"displayName":"theirs","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}}`,
		securityGroupType: `{"id":%q,"displayName":"theirs"}`,
	}
	for _, k := range rowKinds() {
		body, tested := bodies[k.typeName]
		if !tested {
			continue
		}
		for _, end := range []string{"own", "advice", "taken", "ignored"} {
			t.Run(k.name+"/"+end, func(t *testing.T) {
				t.Parallel()
				c, name := newCLIRun(t), dashed("uid-real", end, k.name)
				bystander := name + "-2"
				rest := "resource \"" + securityGroupType + "\" \"kept\" {\n  id = \"" + bystander + "\"\n}\n"
				stoppedFirstRelease(t, c, mirror, k, name, rest)
				c.destroyOnCleanup()
				bystanderPath := scopedAPIPath("/networking/security-groups")(bystander)
				keptUID := fakeUID(t, bystanderPath)
				awaitSettled(t, k.path(name))
				if end == "own" {
					out := c.must("plan")
					mustSay(t, "the plan", out, assumed)
					if strings.Contains(out, foreign) {
						t.Errorf("the plan doubts the object that the stopped run changed:\n%s", out)
					}
					c.must("apply", "-auto-approve")
					mustSay(t, "the next plan", c.must("plan"), "No changes.")
					return
				}
				removeInterruptedReplacementFromFake(t, k.path(name))
				if err := postFake(strings.TrimSuffix(k.path(name), "/"+name), fmt.Sprintf(body, name)); err != nil {
					t.Fatal(err)
				}
				awaitSettled(t, k.path(name))
				theirs := fakeUID(t, k.path(name))
				if end == "ignored" {
					// This plan leaves every setting alone, so it can't report a setting change.
					config := strings.TrimSuffix(strings.TrimSpace(k.config(name, "after")), "}")
					c.write(config + "  lifecycle {\n    ignore_changes = all\n  }\n}\n" + rest)
					out := c.must("plan")
					mustSay(t, "the plan", out, assumed, "State recorded another value for its", "`display_name`")
					if strings.Contains(out, foreign) {
						t.Errorf("the plan says it changes a setting it ignores:\n%s", out)
					}
					return
				}
				mustSay(t, "the plan", c.must("plan"), assumed, foreign, "`display_name`", "terraform state rm '<address>'")
				mustSay(t, "the destroy plan", c.must("plan", "-destroy"), assumed, "State recorded another value for its", "`display_name`")
				mustSay(t, "the plan with no refresh", c.must("plan", "-refresh=false"), "The apply has to find out")
				if end == "taken" {
					c.must("apply", "-auto-approve")
					mustSay(t, "the next plan", c.must("plan"), "No changes.")
				} else {
					c.must("state", "rm", k.address())
					c.write(rest)
					c.must("apply", "-auto-approve")
				}
				if got := fakeUID(t, k.path(name)); got != theirs {
					t.Errorf("the object has UID %q, want %q", got, theirs)
				}
				if got := fakeUID(t, bystanderPath); got != keptUID {
					t.Errorf("the other group has UID %q, want %q", got, keptUID)
				}
				c.must("destroy", "-auto-approve")
				if end == "advice" {
					if got := fakeUID(t, k.path(name)); got != theirs {
						t.Errorf("the destroy left UID %q, want %q", got, theirs)
					}
					removeInterruptedReplacementFromFake(t, k.path(name))
				}
			})
		}
	}
}
