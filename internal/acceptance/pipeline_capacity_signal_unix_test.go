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
	for _, want := range []string{"interrupted while the capacity blocker was held", "capacity blocker confirmed absent with a fresh 404"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("signal check didn't reach %q:\n%s", want, out)
		}
	}
}

func capacitySignalChild(t *testing.T) {
	t.Helper()
	interrupted, stop := capacitySignals()
	defer stop()
	capacitySendSignal(t)
	select {
	case <-time.After(2 * time.Second):
		t.Fatal("first signal wasn't captured")
	case <-interrupted.Done():
	}
	deleted := capacityDelete(204)
	deleted.check = func(_ *http.Request) { capacitySendSignal(t) }
	b, _ := capacityStandIn(t, capacityGet(200, capacityOwned("active", "")), deleted, capacityGet(404, ""))
	b.finish(interrupted, t, stop)
}

func capacitySendSignal(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Error(err)
	}
}
