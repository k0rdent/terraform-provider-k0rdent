//go:build unix

package realapi

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// TestOperationLimitIsNeverShorterThanTheExamples checks that the operation
// limit covers the full example's timeouts even when the configured limit is
// shorter.
func TestOperationLimitIsNeverShorterThanTheExamples(t *testing.T) {
	example := readText("../../examples/walkthrough/full/main.tf")
	limits := regexp.MustCompile(`(?m)^ +(?:create|update|delete) = "([^"]+)"`).FindAllStringSubmatch(example, -1)
	if len(limits) == 0 {
		t.Fatal("the full example sets no timeouts")
	}
	for _, tc := range []struct{ set, want string }{{"", "3h"}, {"2h", "3h"}, {"10m", "3h"}, {"3h", "3h"}, {"5h", "5h"}, {"soon", "soon"}} {
		t.Setenv(envVar("OPERATION_TIMEOUT"), tc.set)
		if got := operationLimit(); got != tc.want {
			t.Errorf("%q gives %q, want %q", tc.set, got, tc.want)
		}
	}
	for _, limit := range limits {
		if allowed, err := time.ParseDuration(limit[1]); err != nil || allowed > operationWindow {
			t.Errorf("the example allows %s, more than the run's %s: %v", limit[1], operationWindow, err)
		}
	}
}

func limited(t *testing.T, script string, limit commandLimit) (time.Duration, string, error) {
	t.Helper()
	return supervisedScript(t, script, limit, nil)
}

// supervisedScript starts the limits once a script that writes the file ready
// has set its traps. A busy machine can take longer to start the shell than the
// limits here last.
func supervisedScript(t *testing.T, script string, limit commandLimit, lostAfter *time.Duration) (time.Duration, string, error) {
	t.Helper()
	var said strings.Builder
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = t.TempDir()
	setProcessGroup(cmd, true)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "> ready") && !testwait.Within(t.Context(), 30*time.Second, 5*time.Millisecond, func(context.Context) bool {
		_, err := os.Stat(filepath.Join(cmd.Dir, "ready"))
		return err == nil
	}) {
		t.Error("the script didn't start")
	}
	var lost chan struct{}
	if lostAfter != nil {
		lost = make(chan struct{})
		time.AfterFunc(*lostAfter, func() { close(lost) })
	}
	start := time.Now()
	watch := supervise(cmd, limit, lost, func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) })
	defer watch.stop()
	err := <-watch.done
	return time.Since(start), readText(filepath.Join(cmd.Dir, "state")), err
}

func TestCommandLimitInterruptsThenKills(t *testing.T) {
	limit := commandLimit{run: 300 * time.Millisecond, grace: 700 * time.Millisecond}
	if _, _, err := limited(t, "exit 0", limit); err != nil {
		t.Errorf("a quick command: %v", err)
	}
	// A command that stops on interrupt preserves its state but still counts as
	// failed.
	took, state, err := limited(t, `trap 'echo saved > state; exit 0' INT; : > ready; while :; do sleep 0.05; done`, commandLimit{run: limit.run, grace: 10 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "after its limit") || state != "saved\n" || took > 10*time.Second {
		t.Errorf("an interrupted command: %v after %s, state %q", err, took, state)
	}
	// If the command ignores the interrupt, the runner kills both the command and
	// its child.
	took, state, err = limited(t, `trap '' INT; sh -c 'echo "$$" > state; : > ready; exec sleep 60' & while :; do sleep 0.05; done`, limit)
	if err == nil || took > 3*time.Second {
		t.Errorf("a deaf command: %v after %s", err, took)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(state))
	if err != nil || pid <= 0 {
		t.Fatalf("the child didn't write a valid PID: %q", state)
	}
	if !testwait.Within(t.Context(), 10*time.Second, 50*time.Millisecond, func(context.Context) bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	}) {
		t.Errorf("the killed command's child %d went on", pid)
	}
}

// TestLostReceiptAndLimitInterruptOnce checks that a failed create recording
// interrupts the command before its deadline. A second interrupt could cause
// state loss.
func TestLostReceiptAndLimitInterruptOnce(t *testing.T) {
	const saving = `trap 'echo int >> state' INT; i=0; : > ready
while [ ! -s state ]; do sleep 0.05; done
while [ $i -lt 12 ]; do sleep 0.05; i=$((i+1)); done; exit 1`
	lost := func(after time.Duration) *time.Duration { return &after }
	limit := commandLimit{run: time.Minute, grace: 10 * time.Second}
	took, state, err := supervisedScript(t, saving, limit, lost(200*time.Millisecond))
	if err == nil || strings.Contains(err.Error(), "after its limit") || state != "int\n" || took > 8*time.Second {
		t.Errorf("lost long before the limit: %v after %s, state %q", err, took, state)
	}
	// The limit passes while the command still winds down.
	took, state, err = supervisedScript(t, saving, commandLimit{run: 500 * time.Millisecond, grace: 10 * time.Second}, lost(300*time.Millisecond))
	if err == nil || state != "int\n" || took > 8*time.Second {
		t.Errorf("lost right before the limit: %v after %s, state %q", err, took, state)
	}
	took, _, err = supervisedScript(t, `trap '' INT; : > ready; while :; do sleep 0.05; done`, commandLimit{run: time.Minute, grace: 500 * time.Millisecond}, lost(0))
	if err == nil || took > 8*time.Second {
		t.Errorf("a deaf command after a lost receipt: %v after %s", err, took)
	}
}

func TestLimitsLeaveRoomForSlowDeletes(t *testing.T) {
	const slowest = 2*time.Hour + 8*time.Minute
	for _, tc := range []struct {
		operation tfOperation
		set       string
		least     time.Duration
	}{{tfDestroy, "", 4 * slowest}, {tfApply, "", 4 * slowest}, {tfDestroy, "5h", 15 * time.Hour}, {tfPlan, "", 30 * time.Minute}, {tfShow, "", time.Minute}} {
		t.Setenv(envVar("OPERATION_TIMEOUT"), tc.set)
		if limit, err := limitFor(tc.operation); err != nil || limit.run < tc.least || limit.run > 24*time.Hour || limit.grace <= 0 {
			t.Errorf("%s with %q: %+v, %v", tc.operation, tc.set, limit, err)
		}
	}
}

// Both runners have to end when Terraform doesn't.
func TestRunnersEndWithAHangingTerraform(t *testing.T) {
	t.Setenv(commandLimitVariable, "1")
	t.Setenv(killGraceVariable, "1")
	var out strings.Builder
	o, dir := newOutput(&out, &out), t.TempDir()
	bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", "trap '' INT; while :; do sleep 0.1; done"))
	r := &tfRun{o: o, bin: bin, dir: dir, results: filepath.Join(dir, "results"), ownGroup: true}
	start := time.Now()
	if err := r.step(t.Context(), "destroy", dir, tfAction{operation: tfDestroy}); err == nil || !strings.Contains(readText(r.results), "FAIL") {
		t.Errorf("a hanging destroy: %v, %s", err, readText(r.results))
	}
	if _, err := r.output(dir, tfAction{operation: tfStateLS}); err == nil {
		t.Error("a hanging state read ended well")
	}
	s := &storage{o: o, bin: bin, dir: dir, run: dir}
	if code := s.tf(io.Discard, tfAction{operation: tfDestroy}); code == 0 {
		t.Error("a hanging storage destroy ended with 0")
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("three hanging commands took %s", took)
	}
}
