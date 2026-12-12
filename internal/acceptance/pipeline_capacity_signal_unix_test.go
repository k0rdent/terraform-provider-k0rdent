//go:build unix

package acceptance

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const capacitySecondSignalSeen = "second SIGTERM captured during the capacity blocker DELETE"

func TestPipelineCapacityBlockerSurvivesSecondSignal(t *testing.T) {
	const child = "K0RDENT_TEST_CAPACITY_SIGNAL_CHILD"
	if os.Getenv(child) == "1" {
		capacitySignalChild(t)
		return
	}
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPipelineCapacityBlockerSurvivesSecondSignal$", "-test.v")
	cmd.Env = append(quietEnviron(), child+"=1", "TF_ACC=", "ACC_REAL_CONFIRM=")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("signal check exited without the expected Go test refusal: %v\n%s", err, out)
	}
	remaining := string(out)
	for _, want := range []string{
		capacitySecondSignalSeen, "capacity blocker confirmed absent with a fresh 404", "interrupted while the capacity blocker was held",
	} {
		_, after, found := strings.Cut(remaining, want)
		if !found {
			t.Fatalf("signal check didn't reach %q:\n%s", want, out)
		}
		remaining = after
	}
}

func capacitySignalChild(t *testing.T) {
	t.Helper()
	delivered := make(chan os.Signal, 1)
	interrupted, stop := capacitySignals(delivered)
	defer stop()
	if !capacitySendSignal(t, delivered) {
		return
	}
	if !errors.Is(interrupted.Err(), context.Canceled) {
		t.Fatal("first signal did not cancel the operation")
	}
	deleted := capacityDelete(204)
	deleted.check = func(_ *http.Request) {
		if capacitySendSignal(t, delivered) {
			t.Log(capacitySecondSignalSeen)
		}
	}
	b, _ := capacityStandIn(t, capacityGet(200, capacityOwned("active", "")), deleted, capacityGet(404, ""))
	b.finish(interrupted, t, stop)
}

func capacitySendSignal(t *testing.T, delivered <-chan os.Signal) bool {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Error(err)
		return false
	}
	select {
	case sig := <-delivered:
		if sig == syscall.SIGTERM {
			return true
		}
		t.Errorf("expected SIGTERM, captured %v", sig)
	case <-time.After(2 * time.Second):
		t.Error("SIGTERM was not captured")
	}
	return false
}
