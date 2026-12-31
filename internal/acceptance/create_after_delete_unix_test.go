//go:build unix

package acceptance

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"testing"
	"time"
)

// applyInterruptedInPause applies and interrupts Terraform once the provider
// logs the pause after the given refusal, which it does before it pauses.
func applyInterruptedInPause(c *cliRun, refusal int) (string, error) {
	c.t.Helper()
	logPath := filepath.Join(c.t.TempDir(), "provider.log")
	c.addEnv("TF_LOG_PROVIDER", "INFO")
	c.addEnv("TF_LOG_PATH", logPath)
	defer c.addEnv("TF_LOG_PROVIDER", "")
	defer c.addEnv("TF_LOG_PATH", "")
	pausing := regexp.MustCompile(fmt.Sprintf(`the platform refused the create for room .*\brefusals=%d\b`, refusal))
	return c.runWithCoreFirstInterruption(func(cmd *exec.Cmd, exited <-chan struct{}) {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-exited:
				c.t.Errorf("the apply ended before it paused after refusal %d", refusal)
				return
			case <-tick.C:
			}
			log, err := os.ReadFile(logPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				c.t.Errorf("read the provider's log: %v", err)
			}
			if !pausing.Match(log) {
				continue
			}
			if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
				c.t.Errorf("interrupt the apply: %v", err)
			}
			return
		}
	}, "apply", "-auto-approve", "-no-color")
}

func TestAccCreate_AfterADeleteInterrupted(t *testing.T) {
	fakeOnly(t, "it refuses creates in front of the fake")
	t.Parallel()
	room := &lateRoom{status: http.StatusConflict, reason: "QUOTA_EXCEEDED", details: quotaDetail(1, 2, 2)}
	c := newLateRoomRun(t, room)
	c.write(lateRoomConfig(clusterType, "acc-late-stop-a", ""))
	c.must("apply", "-auto-approve")
	c.write(lateRoomConfig(clusterType, "acc-late-stop-b", ""))
	room.next(100)
	start := time.Now()
	out, err := applyInterruptedInPause(c, 2)
	if err == nil || time.Since(start) > 30*time.Second {
		t.Fatalf("the interrupted apply ended after %s with %v:\n%s", time.Since(start), err, out)
	}
	mustSay(t, "interrupted apply", out, "Could not create the cluster", "wait for the deleted object's room ended")
	requireNoManagedState(t, c)
	room.next(0)
	c.step("apply again", 0, "1 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

// Nothing is sent after the first refusal, and the error says so.
func TestAccCreate_AfterADeleteInterruptedInTheFirstPause(t *testing.T) {
	fakeOnly(t, "it refuses creates in front of the fake")
	t.Parallel()
	room := &lateRoom{status: http.StatusConflict, reason: "QUOTA_EXCEEDED", details: quotaDetail(1, 2, 2)}
	c := newLateRoomRun(t, room)
	c.write(lateRoomConfig(clusterType, "acc-late-first-a", ""))
	c.must("apply", "-auto-approve")
	c.write(lateRoomConfig(clusterType, "acc-late-first-b", ""))
	room.next(100)
	out, err := applyInterruptedInPause(c, 1)
	if n := room.creates(); err == nil || n != 1 {
		t.Fatalf("the interrupted apply sent %d creates and ended with %v, want one and an error:\n%s", n, err, out)
	}
	mustSay(t, "interrupted apply", out, "Could not create the cluster", "stopped before retrying the create")
	requireNoManagedState(t, c)
	room.next(0)
	c.step("apply again", 0, "1 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
}
